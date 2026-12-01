package operator

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base32"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/blang/semver"
	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	certmanagerv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	mdbstatus "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/user"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/api"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/apierror"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/backup"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/agents"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstring"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/create"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/project"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/secrets"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	khandler "github.com/mongodb/mongodb-kubernetes/pkg/handler"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/annotations"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/configmap"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	tlspkg "github.com/mongodb/mongodb-kubernetes/pkg/tls"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/identifiable"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/stringutil"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/versionutil"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault/vaultwatcher"
)

var OmUpdateChannel chan event.GenericEvent

const (
	oldestSupportedOpsManagerVersion = "5.0.0"
	programmaticKeyVersion           = "5.0.0"
)

type S3ConfigGetter interface {
	GetAuthenticationModes() []string
	GetResourceName() string
	BuildConnectionString(username, password, connectionStringDatabase string, scheme connectionstring.Scheme, connectionParams map[string]string) string
}

// OpsManagerReconciler is a controller implementation.
// It's Reconciler function is called by Controller Runtime.
// WARNING: do not put any mutable state into this class. Controller runtime uses and shares a single instance of it.
type OpsManagerReconciler struct {
	*ReconcileCommonController
	omInitializer          api.Initializer
	omAdminProvider        api.AdminProvider
	omConnectionFactory    om.ConnectionFactory
	oldestSupportedVersion semver.Version
	programmaticKeyVersion semver.Version

	memberClustersMap map[string]client.Client

	imageUrls                  images.ImageUrls
	initDatabaseVersion        string
	initOpsManagerImageVersion string
	defaultArchitecture        architectures.DefaultArchitecture
	defaultImageType           architectures.ImageType
	// certManagerReadiness is decided once at startup; it gates the Certificate watch and managed
	// certificate preparation against cert-manager CRDs and RBAC.
	certManagerReadiness certs.CertManagerReadiness
}

var _ reconcile.Reconciler = &OpsManagerReconciler{}

func NewOpsManagerReconciler(ctx context.Context, kubeClient client.Client, memberClustersMap map[string]client.Client, imageUrls images.ImageUrls, initDatabaseVersion, initOpsManagerImageVersion string, defaultArchitecture architectures.DefaultArchitecture, defaultImageType architectures.ImageType, omFunc om.ConnectionFactory, initializer api.Initializer, adminProvider api.AdminProvider) *OpsManagerReconciler {
	return &OpsManagerReconciler{
		ReconcileCommonController:  NewReconcileCommonController(ctx, kubeClient, nil),
		omConnectionFactory:        omFunc,
		omInitializer:              initializer,
		omAdminProvider:            adminProvider,
		oldestSupportedVersion:     semver.MustParse(oldestSupportedOpsManagerVersion),
		programmaticKeyVersion:     semver.MustParse(programmaticKeyVersion),
		memberClustersMap:          memberClustersMap,
		imageUrls:                  imageUrls,
		initDatabaseVersion:        initDatabaseVersion,
		initOpsManagerImageVersion: initOpsManagerImageVersion,
		defaultArchitecture:        defaultArchitecture,
		defaultImageType:           defaultImageType,
	}
}

type OMDeploymentState struct {
	CommonDeploymentState `json:",inline"`
	LicenseSecretRef      string `json:"licenseSecretRef,omitempty"`
}

func NewOMDeploymentState() *OMDeploymentState {
	return &OMDeploymentState{CommonDeploymentState: CommonDeploymentState{ClusterMapping: map[string]int{}}}
}

// OpsManagerReconcilerHelper is a type containing the state and logic for a SINGLE reconcile execution.
// This object is NOT shared between multiple reconcile invocations in contrast to OpsManagerReconciler where
// we cannot store state of the current reconcile.
type OpsManagerReconcilerHelper struct {
	opsManager      *omv1.MongoDBOpsManager
	memberClusters  []multicluster.MemberCluster
	stateStore      *StateStore[OMDeploymentState]
	deploymentState *OMDeploymentState
	// readOnly skips all state writes during construction (migration write, cluster mapping save,
	// legacy ConfigMap writes) - used for deletion cleanup.
	readOnly bool
}

func NewOpsManagerReconcilerHelper(ctx context.Context, opsManagerReconciler *OpsManagerReconciler, opsManager *omv1.MongoDBOpsManager, globalMemberClustersMap map[string]client.Client, log *zap.SugaredLogger) (*OpsManagerReconcilerHelper, error) {
	return newOpsManagerReconcilerHelper(ctx, opsManagerReconciler, opsManager, globalMemberClustersMap, false, log)
}

// NewReadOnlyOpsManagerReconcilerHelper builds the helper without writing any state back to the
// cluster, for callers that only need the member-cluster topology (deletion cleanup). Historical
// clusters from the persisted cluster mapping are added so zero-member or removed clusters are
// still covered by finalization.
func NewReadOnlyOpsManagerReconcilerHelper(ctx context.Context, opsManagerReconciler *OpsManagerReconciler, opsManager *omv1.MongoDBOpsManager, globalMemberClustersMap map[string]client.Client, log *zap.SugaredLogger) (*OpsManagerReconcilerHelper, error) {
	return newOpsManagerReconcilerHelper(ctx, opsManagerReconciler, opsManager, globalMemberClustersMap, true, log)
}

func newOpsManagerReconcilerHelper(ctx context.Context, opsManagerReconciler *OpsManagerReconciler, opsManager *omv1.MongoDBOpsManager, globalMemberClustersMap map[string]client.Client, readOnly bool, log *zap.SugaredLogger) (*OpsManagerReconcilerHelper, error) {
	reconcilerHelper := OpsManagerReconcilerHelper{
		opsManager: opsManager,
		readOnly:   readOnly,
	}

	if !opsManager.Spec.IsMultiCluster() {
		reconcilerHelper.memberClusters = []multicluster.MemberCluster{multicluster.GetLegacyCentralMemberCluster(opsManager.Spec.Replicas, 0, opsManagerReconciler.client, opsManagerReconciler.SecretClient)}
		return &reconcilerHelper, nil
	}

	if !readOnly {
		if len(globalMemberClustersMap) == 0 {
			return nil, xerrors.Errorf("member clusters have to be initialized for MultiCluster OpsManager topology")
		}

		// here we access ClusterSpecList directly, as we have to check what's been defined in yaml
		if len(opsManager.Spec.ClusterSpecList) == 0 {
			return nil, xerrors.Errorf("for MongoDBOpsManager.spec.Topology = MultiCluster, clusterSpecList has to be non empty")
		}
	}

	clusterNamesFromClusterSpecList := util.Transform(opsManager.GetClusterSpecList(), func(clusterSpecItem omv1.ClusterSpecOMItem) string {
		return clusterSpecItem.ClusterName
	})
	if err := reconcilerHelper.initializeStateStore(ctx, opsManagerReconciler, opsManager, globalMemberClustersMap, log, clusterNamesFromClusterSpecList); err != nil {
		return nil, xerrors.Errorf("failed to initialize OM state store: %w", err)
	}

	for _, clusterSpecItem := range opsManager.GetClusterSpecList() {
		var memberClusterKubeClient kubernetesClient.Client
		var memberClusterSecretClient secrets.SecretClient
		memberClusterClient, ok := globalMemberClustersMap[clusterSpecItem.ClusterName]
		if !ok {
			var clusterList []string
			for m := range globalMemberClustersMap {
				clusterList = append(clusterList, m)
			}
			log.Warnf("Member cluster %s specified in clusterSpecList is not found in the list of operator's member clusters: %+v. "+
				"Assuming the cluster is down. It will be ignored from reconciliation.", clusterSpecItem.ClusterName, clusterList)
		} else {
			memberClusterKubeClient = kubernetesClient.NewClient(memberClusterClient)
			memberClusterSecretClient = secrets.SecretClient{
				VaultClient: nil, // Vault is not supported yet on multicluster
				KubeClient:  memberClusterKubeClient,
			}
		}

		reconcilerHelper.memberClusters = append(reconcilerHelper.memberClusters, multicluster.MemberCluster{
			Name:         clusterSpecItem.ClusterName,
			Index:        reconcilerHelper.deploymentState.ClusterMapping[clusterSpecItem.ClusterName],
			Client:       memberClusterKubeClient,
			SecretClient: memberClusterSecretClient,
			// TODO should we do lastAppliedMember map like in AppDB?
			Replicas: clusterSpecItem.Members,
			Active:   true,
			Healthy:  memberClusterKubeClient != nil,
		})
	}

	if readOnly {
		reconcilerHelper.addHistoricalMemberClusters(globalMemberClustersMap, log)
	}

	return &reconcilerHelper, nil
}

// addHistoricalMemberClusters appends clusters known only from the persisted cluster mapping. They
// have no current replicas but may still own Kubernetes resources, so deletion must cover them.
func (r *OpsManagerReconcilerHelper) addHistoricalMemberClusters(globalMemberClustersMap map[string]client.Client, log *zap.SugaredLogger) {
	present := make(map[string]struct{}, len(r.memberClusters))
	for _, memberCluster := range r.memberClusters {
		present[memberCluster.Name] = struct{}{}
	}
	for clusterName, index := range r.deploymentState.ClusterMapping {
		if _, ok := present[clusterName]; ok {
			continue
		}
		var memberClusterKubeClient kubernetesClient.Client
		memberClusterClient, ok := globalMemberClustersMap[clusterName]
		if !ok {
			log.Warnf("Historical member cluster %s is not found in the list of operator's member clusters; its resources cannot be swept", clusterName)
		} else {
			memberClusterKubeClient = kubernetesClient.NewClient(memberClusterClient)
		}
		r.memberClusters = append(r.memberClusters, multicluster.MemberCluster{
			Name:    clusterName,
			Index:   index,
			Client:  memberClusterKubeClient,
			Active:  false,
			Healthy: memberClusterKubeClient != nil,
		})
	}
	slices.SortStableFunc(r.memberClusters, func(a, b multicluster.MemberCluster) int {
		if a.Index != b.Index {
			return a.Index - b.Index
		}
		return strings.Compare(a.Name, b.Name)
	})
}

func (r *OpsManagerReconcilerHelper) initializeStateStore(ctx context.Context, reconciler *OpsManagerReconciler, opsManager *omv1.MongoDBOpsManager, globalMemberClustersMap map[string]client.Client, log *zap.SugaredLogger, clusterNamesFromClusterSpecList []string) error {
	r.deploymentState = NewOMDeploymentState()

	r.stateStore = NewStateStore[OMDeploymentState](opsManager, kube.BaseOwnerReference(opsManager), reconciler.client)
	if state, err := r.stateStore.ReadState(ctx); err != nil {
		if apiErrors.IsNotFound(err) {
			// If the deployment state config map is missing, then it might be either:
			//  - fresh deployment
			//  - existing deployment, but it's a first reconcile on the operator version with the new deployment state
			//  - existing deployment, but for some reason the deployment state config map has been deleted
			// In all cases, the deployment config map will be recreated from the state we're keeping and maintaining in
			// the old place (in annotations, spec.status, config maps) in order to allow for the downgrade of the operator.
			if err := r.migrateToNewDeploymentState(ctx, opsManager, reconciler.client); err != nil {
				return err
			}
			// Here we don't use saveOMState wrapper, as we don't need to write the legacy state.
			// Read-only callers (deletion cleanup) migrate in memory and must not create the state
			// ConfigMap: finalization has its own immutable snapshot.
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
	}

	r.deploymentState.ClusterMapping = multicluster.AssignIndexesForMemberClusterNames(r.deploymentState.ClusterMapping, clusterNamesFromClusterSpecList)

	if !r.readOnly {
		if err := r.saveOMState(ctx, opsManager, reconciler.client, log); err != nil {
			return err
		}
	}

	return nil
}

func (r *OpsManagerReconcilerHelper) saveOMState(ctx context.Context, spec *omv1.MongoDBOpsManager, client kubernetesClient.Client, log *zap.SugaredLogger) error {
	if err := r.stateStore.WriteState(ctx, r.deploymentState, log); err != nil {
		return err
	}
	if err := r.writeLegacyStateConfigMap(ctx, spec, client, log); err != nil {
		return err
	}
	return nil
}

// writeLegacyStateConfigMap converts the DeploymentState to the legacy Config Map and write it to the cluster
func (r *OpsManagerReconcilerHelper) writeLegacyStateConfigMap(ctx context.Context, spec *omv1.MongoDBOpsManager, client kubernetesClient.Client, log *zap.SugaredLogger) error {
	// ClusterMapping ConfigMap
	mappingConfigMapData := map[string]string{}
	for k, v := range r.deploymentState.ClusterMapping {
		mappingConfigMapData[k] = fmt.Sprintf("%d", v)
	}
	mappingConfigMap := configmap.Builder().
		SetName(spec.ClusterMappingConfigMapName()).
		SetLabels(spec.GetOwnerLabels()).
		SetOwnerReferences(kube.BaseOwnerReference(r.opsManager)).
		SetNamespace(spec.Namespace).
		SetData(mappingConfigMapData).
		Build()
	if err := configmap.CreateOrUpdate(ctx, client, mappingConfigMap); err != nil {
		return xerrors.Errorf("failed to update cluster mapping configmap %s: %w", spec.ClusterMappingConfigMapName(), err)
	}
	log.Debugf("Saving cluster mapping configmap %s: %v", spec.ClusterMappingConfigMapName(), mappingConfigMapData)

	return nil
}

func (r *OpsManagerReconcilerHelper) GetMemberClusters() []multicluster.MemberCluster {
	return r.memberClusters
}

func (r *OpsManagerReconcilerHelper) getHealthyMemberClusters() []multicluster.MemberCluster {
	var healthyMemberClusters []multicluster.MemberCluster
	for i := 0; i < len(r.memberClusters); i++ {
		if r.memberClusters[i].Healthy {
			healthyMemberClusters = append(healthyMemberClusters, r.memberClusters[i])
		}
	}

	return healthyMemberClusters
}

type backupDaemonFQDN struct {
	hostname          string
	memberClusterName string
}

// BackupDaemonHeadlessFQDNs returns headless FQDNs for backup daemons for all member clusters.
// It's used primarily for registering backup daemon instances in Ops Manager.
func (r *OpsManagerReconcilerHelper) BackupDaemonHeadlessFQDNs() []backupDaemonFQDN {
	var fqdns []backupDaemonFQDN
	for _, memberCluster := range r.GetMemberClusters() {
		clusterHostnames, _ := dns.GetDNSNames(r.BackupDaemonStatefulSetNameForMemberCluster(memberCluster), r.BackupDaemonHeadlessServiceNameForMemberCluster(memberCluster),
			r.opsManager.Namespace, r.opsManager.Spec.GetClusterDomain(), r.BackupDaemonMembersForMemberCluster(memberCluster), nil)
		for _, hostname := range clusterHostnames {
			fqdns = append(fqdns, backupDaemonFQDN{hostname: hostname, memberClusterName: memberCluster.Name})
		}

	}

	return fqdns
}

func (r *OpsManagerReconcilerHelper) BackupDaemonMembersForMemberCluster(memberCluster multicluster.MemberCluster) int {
	clusterSpecOMItem := r.getClusterSpecOMItem(memberCluster.Name)
	if clusterSpecOMItem.Backup != nil {
		return clusterSpecOMItem.Backup.Members
	}
	return 0
}

func (r *OpsManagerReconcilerHelper) OpsManagerMembersForMemberCluster(memberCluster multicluster.MemberCluster) int {
	clusterSpecOMItem := r.getClusterSpecOMItem(memberCluster.Name)
	return clusterSpecOMItem.Members
}

func (r *OpsManagerReconcilerHelper) getClusterSpecOMItem(clusterName string) omv1.ClusterSpecOMItem {
	idx := slices.IndexFunc(r.opsManager.GetClusterSpecList(), func(clusterSpecOMItem omv1.ClusterSpecOMItem) bool {
		return clusterSpecOMItem.ClusterName == clusterName
	})
	if idx == -1 {
		panic(fmt.Errorf("member cluster %s not found in OM's clusterSpecList", clusterName))
	}

	return r.opsManager.GetClusterSpecList()[idx]
}

func (r *OpsManagerReconcilerHelper) OpsManagerStatefulSetNameForMemberCluster(memberCluster multicluster.MemberCluster) string {
	if memberCluster.Legacy {
		return r.opsManager.Name
	}

	return fmt.Sprintf("%s-%d", r.opsManager.Name, memberCluster.Index)
}

func (r *OpsManagerReconcilerHelper) BackupDaemonStatefulSetNameForMemberCluster(memberCluster multicluster.MemberCluster) string {
	if memberCluster.Legacy {
		return r.opsManager.BackupDaemonStatefulSetName()
	}

	return r.opsManager.BackupDaemonStatefulSetNameForClusterIndex(memberCluster.Index)
}

func (r *OpsManagerReconcilerHelper) BackupDaemonHeadlessServiceNameForMemberCluster(memberCluster multicluster.MemberCluster) string {
	if memberCluster.Legacy {
		return r.opsManager.BackupDaemonServiceName()
	}

	return r.opsManager.BackupDaemonHeadlessServiceNameForClusterIndex(memberCluster.Index)
}

func (r *OpsManagerReconcilerHelper) BackupDaemonPodServiceNameForMemberCluster(memberCluster multicluster.MemberCluster) []string {
	if memberCluster.Legacy {
		hostnames, _ := dns.GetDNSNames(r.BackupDaemonStatefulSetNameForMemberCluster(memberCluster), r.BackupDaemonHeadlessServiceNameForMemberCluster(memberCluster),
			r.opsManager.Namespace, r.opsManager.Spec.GetClusterDomain(), r.BackupDaemonMembersForMemberCluster(memberCluster), nil)
		return hostnames
	}

	var hostnames []string
	for podIdx := 0; podIdx < r.BackupDaemonMembersForMemberCluster(memberCluster); podIdx++ {
		hostnames = append(hostnames, fmt.Sprintf("%s-%d-svc", r.BackupDaemonStatefulSetNameForMemberCluster(memberCluster), podIdx))
	}

	return hostnames
}

func (r *OpsManagerReconcilerHelper) migrateToNewDeploymentState(ctx context.Context, om *omv1.MongoDBOpsManager, centralClient kubernetesClient.Client) error {
	legacyMemberClusterMapping, err := getLegacyMemberClusterMapping(ctx, om.Namespace, om.ClusterMappingConfigMapName(), centralClient)
	if apiErrors.IsNotFound(err) || !om.Spec.IsMultiCluster() {
		legacyMemberClusterMapping = map[string]int{}
	} else if err != nil {
		return err
	}

	r.deploymentState.ClusterMapping = legacyMemberClusterMapping

	return nil
}

// +kubebuilder:rbac:groups=mongodb.com,resources={opsmanagers,opsmanagers/status,opsmanagers/finalizers},verbs=*,namespace=placeholder

// Reconcile performs the reconciliation logic for AppDB, Ops Manager and Backup
// AppDB is reconciled first (independent of Ops Manager as the agent is run in headless mode) and
// Ops Manager statefulset is created then.
// Backup daemon statefulset is created/updated and configured optionally if backup is enabled.
// Note, that the pointer to ops manager resource is used in 'Reconcile' method as resource status is mutated
// many times during reconciliation, and It's important to keep updates to avoid status override
func (r *OpsManagerReconciler) Reconcile(ctx context.Context, request reconcile.Request) (res reconcile.Result, e error) {
	log := zap.S().With("OpsManager", request.NamespacedName)

	opsManager := &omv1.MongoDBOpsManager{}

	opsManagerExtraStatusParams := mdbstatus.NewOMPartOption(mdbstatus.OpsManager)

	if reconcileResult, err := r.readOpsManagerResource(ctx, request, opsManager, log); err != nil {
		return reconcileResult, err
	}

	// Deletion runs even when reconciliation is disabled, otherwise the finalizer would hold the resource forever.
	if !opsManager.DeletionTimestamp.IsZero() {
		return r.reconcileDeletion(ctx, opsManager, log)
	}

	if opsManager.IsReconciliationDisabled() {
		log.Infof("OpsManager %s/%s reconciliation disabled by %s annotation; skipping",
			opsManager.Namespace, opsManager.Name, util.DisableReconciliationAnnotation)
		return reconcile.Result{}, nil
	}

	// Before validation: an invalid resource must still be finalized when it is deleted.
	if err := r.ensureFinalizer(ctx, opsManager, util.OpsManagerFinalizer, log); err != nil {
		return reconcile.Result{}, err
	}

	log.Info("-> OpsManager.Reconcile")
	log.Infow("OpsManager.Spec", "spec", opsManager.Spec)
	log.Infow("OpsManager.Status", "status", opsManager.Status)

	// We perform this check here and not inside the validation because we don't want to put OM in failed state
	// just log the error and put in the "Unsupported" state
	semverVersion, err := versionutil.StringToSemverVersion(opsManager.Spec.Version)
	if err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Invalid("%s is not a valid version", opsManager.Spec.Version), log, opsManagerExtraStatusParams)
	}
	if semverVersion.LT(r.oldestSupportedVersion) {
		return r.updateStatus(ctx, opsManager, workflow.Unsupported("Ops Manager Version %s is not supported by this version of the operator. Please upgrade to a version >=%s", opsManager.Spec.Version, oldestSupportedOpsManagerVersion), log, opsManagerExtraStatusParams)
	}

	if part, err := opsManager.ProcessValidationsOnReconcile(); err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Invalid("%s", err.Error()), log, mdbstatus.NewOMPartOption(part))
	}

	if err := ensureSharedGlobalResources(ctx, r.client, opsManager); err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(xerrors.Errorf("Error ensuring shared global resources %w", err)), log, opsManagerExtraStatusParams)
	}

	r.configureWatchersForDynamicResources(ctx, opsManager, log)

	emptyResult := reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}
	retryResult := reconcile.Result{RequeueAfter: time.Second}

	appDbReconciler, appDBReconcilerErr := r.createAppDBReconcile(ctx, opsManager, log)
	if appDBReconcilerErr != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(xerrors.Errorf("Error initializing AppDB reconciler: %w", appDBReconcilerErr)), log, opsManagerExtraStatusParams)
	}

	opsManagerReconcilerHelper, err := NewOpsManagerReconcilerHelper(ctx, r, opsManager, r.memberClustersMap, log)
	if err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(err), log, opsManagerExtraStatusParams)
	}

	// AppDB agents need the Ops Manager CA before their project configuration is read.
	if result, blocked, err := r.prepareManagedCertificates(ctx, opsManager, opsManagerReconcilerHelper, log); err != nil {
		return result, err
	} else if blocked {
		return result, nil
	}

	// Ops Manager reads the AppDB CA when it starts. A different AppDB CA has to be mounted
	// before AppDB presents the new leaf, or the running Java client rejects the handshake.
	if needsRestart, status := appDBCAChangeNeedsOpsManagerRestart(ctx, r.client, opsManager); !status.IsOK() {
		return r.updateStatus(ctx, opsManager, status, log, mdbstatus.NewOMPartOption(mdbstatus.AppDb))
	} else if needsRestart {
		appDBConfig, err := appDbReconciler.GetAppDBConfig(ctx, opsManager, log)
		if err != nil {
			return r.updateStatus(ctx, opsManager, workflow.Failed(err), log, opsManagerExtraStatusParams)
		}
		initOpsManagerImage := images.ContainerImage(r.imageUrls, util.InitOpsManagerImageUrl, r.initOpsManagerImageVersion)
		opsManagerImage := images.ContainerImage(r.imageUrls, util.OpsManagerImageUrl, opsManager.Spec.Version)
		if status, _ := r.reconcileOpsManager(ctx, opsManagerReconcilerHelper, opsManager, appDBConfig, initOpsManagerImage, opsManagerImage, log); !status.IsOK() {
			return r.updateStatus(ctx, opsManager, status, log, opsManagerExtraStatusParams)
		}
		return r.updateStatus(ctx, opsManager, workflow.Pending("Ops Manager must restart onto the AppDB CA bundle before AppDB changes CA"), log, mdbstatus.NewOMPartOption(mdbstatus.AppDb))
	}

	// 1. Reconcile AppDB
	result, err := appDbReconciler.ReconcileAppDB(ctx, opsManager)
	if err != nil || (result != emptyResult && result != retryResult) {
		return result, err
	}

	appDBConfig, err := appDbReconciler.GetAppDBConfig(ctx, opsManager, log)
	if err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(err), log, opsManagerExtraStatusParams)
	}

	initOpsManagerImage := images.ContainerImage(r.imageUrls, util.InitOpsManagerImageUrl, r.initOpsManagerImageVersion)
	opsManagerImage := images.ContainerImage(r.imageUrls, util.OpsManagerImageUrl, opsManager.Spec.Version)

	// 2. Reconcile Ops Manager
	opsManagerStatus, omAdmin := r.reconcileOpsManager(ctx, opsManagerReconcilerHelper, opsManager, appDBConfig, initOpsManagerImage, opsManagerImage, log)
	if !opsManagerStatus.IsOK() {
		return r.updateStatus(ctx, opsManager, opsManagerStatus, log, opsManagerExtraStatusParams, mdbstatus.NewBaseUrlOption(opsManager.CentralURL()))
	}

	licenseStatus := r.ensureOpsManagerLicense(ctx, opsManager, omAdmin, log)

	if _, err := r.updateStatus(ctx, opsManager, licenseStatus, log, mdbstatus.NewOMPartOption(mdbstatus.OpsManager), mdbstatus.NewBaseUrlOption(opsManager.CentralURL())); err != nil {
		return reconcile.Result{}, err
	}

	// the AppDB still needs to configure monitoring, now that Ops Manager has been created
	// we can finish this configuration.
	if result == retryResult {
		log.Infof("Requeuing reconciliation to configure AppDB monitoring in Ops Manager.")
		return result, nil
	}

	// 3. Reconcile Backup Daemon
	if backupStatus := r.reconcileBackupDaemon(ctx, opsManagerReconcilerHelper, opsManager, omAdmin, appDBConfig, initOpsManagerImage, opsManagerImage, log); !backupStatus.IsOK() {
		return r.updateBackupStatus(ctx, opsManager, backupStatus, log)
	}

	annotationsToAdd, err := getAnnotationsForOpsManagerResource(opsManager)
	if err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(err), log)
	}

	if vault.IsVaultSecretBackend() {
		vaultMap := make(map[string]string)
		for _, s := range opsManager.GetSecretsMountedIntoPod() {
			path := fmt.Sprintf("%s/%s/%s", r.VaultClient.OpsManagerSecretMetadataPath(), opsManager.Namespace, s)
			vaultMap = merge.StringToStringMap(vaultMap, r.VaultClient.GetSecretAnnotation(path))
		}
		if opsManager.IsInternalAppDB() {
			for _, s := range opsManager.Spec.AppDB.GetSecretsMountedIntoPod() {
				path := fmt.Sprintf("%s/%s/%s", r.VaultClient.AppDBSecretMetadataPath(), opsManager.Namespace, s)
				vaultMap = merge.StringToStringMap(vaultMap, r.VaultClient.GetSecretAnnotation(path))
			}
		}

		maps.Copy(annotationsToAdd, vaultMap)
	}

	if err := annotations.SetAnnotations(ctx, opsManager, annotationsToAdd, r.client); err != nil {
		return r.updateStatus(ctx, opsManager, workflow.Failed(err), log)
	}
	// All statuses are updated by now - we don't need to update any others - just return
	log.Info("Finished reconciliation for MongoDbOpsManager!")
	successResult, err := licenseStatus.ReconcileResult()
	if err != nil {
		return successResult, err
	}
	return requeueForCertificateReissue(successResult, r.reissueManagedCertificatesOnRotatedCA(ctx, opsManager, log)), nil
}

func (r *OpsManagerReconciler) createAppDBReconcile(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (AppDBReconciler, error) {
	if opsManager.IsInternalAppDB() {
		return r.createNewAppDBReconciler(ctx, opsManager, log)
	}

	return r.createNewExternalAppDBReconciler(log), nil
}

type componentCertificateResult struct {
	part      mdbstatus.Part
	status    workflow.Status
	condition *metav1.Condition
	// pruneTarget is the Ops Manager prune target of this certificate scope
	// (certs.OpsManagerPruneTargetOM, certs.OpsManagerPruneTargetAppDB or
	// certs.OpsManagerPruneTargetBackup).
	pruneTarget string
	// managed reports whether this reconcile enabled and prepared the component's managed
	// certificates. Only a managed component can have applied a requested prune.
	managed bool
	// pruneApplied reports that the component applied a requested prune of the previous CA.
	pruneApplied bool
}

func (r *OpsManagerReconciler) prepareManagedCertificates(ctx context.Context, opsManager *omv1.MongoDBOpsManager, helper *OpsManagerReconcilerHelper, log *zap.SugaredLogger) (reconcile.Result, bool, error) {
	results := []componentCertificateResult{
		r.ensureOpsManagerCertificateAndCA(ctx, opsManager, log),
		r.ensureAppDBCertAndCA(ctx, opsManager, log),
		r.ensureBackupCertAndCA(ctx, opsManager, helper, log),
	}

	r.applyManagedCertificateMigrationTrustPreflight(ctx, opsManager, results, log)

	return r.applyManagedCertificateResults(ctx, opsManager, results, log)
}

// applyManagedCertificateMigrationTrustPreflight reads the successful-spec checkpoint only when a
// successfully prepared component can need the trust check. Pending issuance, an unmanaged
// component and an external AppDB never cause a checkpoint read.
func (r *OpsManagerReconciler) applyManagedCertificateMigrationTrustPreflight(ctx context.Context, opsManager *omv1.MongoDBOpsManager, results []componentCertificateResult, log *zap.SugaredLogger) {
	parts := managedCertificateMigrationPreflightParts(opsManager, results)
	if len(parts) == 0 {
		return
	}

	lastSpec, err := opsManager.GetLastSpec()
	if err == nil && lastSpec == nil {
		return
	}

	for i := range results {
		result := &results[i]
		if !result.managed || !result.status.IsOK() || !slices.Contains(parts, result.part) {
			continue
		}
		var status workflow.Status
		switch {
		case err != nil:
			status = workflow.Failed(xerrors.Errorf("%s cannot migrate to operator-managed certificates: %s annotation cannot be decoded: %s", componentCertificateName(result.part), util.LastAchievedSpec, err))
		case result.part == mdbstatus.OpsManager:
			status = opsManagerMigrationTrustStatus(ctx, r.client, opsManager, lastSpec)
		default:
			status = appDBMigrationTrustStatus(ctx, r.client, opsManager, lastSpec)
		}
		if !status.IsOK() {
			condition := certs.IssuanceFailedCondition(status.Message())
			result.status, result.condition = status, &condition
			log.Warnf("Refusing the migration to operator-managed certificates: %s", status.Message())
		}
	}
}

// managedCertificateMigrationPreflightParts returns the successfully prepared components that can
// need the trust preflight: Ops Manager managed TLS and an internal managed AppDB.
func managedCertificateMigrationPreflightParts(opsManager *omv1.MongoDBOpsManager, results []componentCertificateResult) []mdbstatus.Part {
	parts := make([]mdbstatus.Part, 0, 2)
	for _, result := range results {
		if !result.managed || !result.status.IsOK() {
			continue
		}
		switch result.part {
		case mdbstatus.OpsManager:
			if opsManager.IsManagedCertificateEnabled() {
				parts = append(parts, result.part)
			}
		case mdbstatus.AppDb:
			appDB := opsManager.Spec.AppDB
			if appDB != nil && opsManager.IsInternalAppDB() && appDB.GetSecurity().IsManagedCertificateEnabled() {
				parts = append(parts, result.part)
			}
		}
	}
	return parts
}

// opsManagerMigrationTrustStatus checks the HTTPS certificate of a detected Ops Manager migration.
func opsManagerMigrationTrustStatus(ctx context.Context, c client.Reader, opsManager *omv1.MongoDBOpsManager, lastSpec *omv1.MongoDBOpsManagerSpec) workflow.Status {
	lastSecurity := lastSpec.Security
	if lastSecurity == nil || (lastSecurity.TLS.SecretRef.Name == "" && lastSecurity.CertificatesSecretsPrefix == "") {
		return workflow.OK()
	}
	if lastSecurity.ManagedCertificate != nil || !opsManager.IsManagedCertificateEnabled() {
		return workflow.OK()
	}

	return certs.VerifyManagedCertificateMigrationTrust(ctx, c, opsManager.Namespace, certs.MigrationTrustCheck{
		Component:                   "Ops Manager",
		LegacyCertificateSecretName: legacyOpsManagerCertificateSecretName(lastSecurity, opsManager.Name),
		LegacyCertificateKey:        legacyOpsManagerCertificateKey,
		ManagedCABundleName:         opsManager.GetOpsManagerCA(),
		IssuedCertificateSecretName: opsManager.TLSCertificateSecretName(),
		LegacyCAConfigMapName:       lastSecurity.TLS.CA,
		LegacyCAConfigMapKey:        util.CaCertMMS,
		AdditionalTrustedCAsField:   "spec.security.managedCertificate.additionalTrustedCAs",
	})
}

// legacyOpsManagerCertificateKey follows the construction rule: a kubernetes.io/tls Secret is
// mounted from tls.crt, anything else is the raw Opaque server.pem file.
func legacyOpsManagerCertificateKey(secret corev1.Secret) string {
	if secret.Type == corev1.SecretTypeTLS {
		return corev1.TLSCertKey
	}
	return "server.pem"
}

// appDBCAChangeNeedsOpsManagerRestart reports that an internal AppDB is moving to a CA the running
// Ops Manager process does not trust. Ops Manager reads the AppDB CA file when it starts and does
// not reload it, so it has to restart onto the managed bundle before AppDB presents the new leaf.
// A retry still sees the legacy last-successful spec, so completion is the ready pod's mount, not
// the migration flag.
func appDBCAChangeNeedsOpsManagerRestart(ctx context.Context, c client.Reader, opsManager *omv1.MongoDBOpsManager) (bool, workflow.Status) {
	appDB := opsManager.Spec.AppDB
	if appDB == nil || !opsManager.IsInternalAppDB() {
		return false, workflow.OK()
	}
	lastSpec, err := opsManager.GetLastSpec()
	if err != nil {
		return false, workflow.Failed(err)
	}
	if lastSpec == nil || lastSpec.AppDB == nil || !mdbv1.IsMigratingToManagedCertificate(lastSpec.AppDB.GetSecurity(), appDB.GetSecurity()) {
		return false, workflow.OK()
	}
	legacyCA := ""
	if lastSpec.AppDB.GetSecurity().TLSConfig != nil {
		legacyCA = lastSpec.AppDB.GetSecurity().TLSConfig.CA
	}
	if legacyCA == "" {
		return false, workflow.OK()
	}

	issued, status := certs.ReadIssuedCertificate(ctx, c, opsManager.Namespace, appDB.GetSecurity().MemberCertificateSecretName(appDB.Name()))
	if !status.IsOK() {
		return false, status
	}
	legacyCAs, status := certs.ReadLegacyCA(ctx, c, opsManager.Namespace, legacyCA, tlspkg.CAConfigMapKey)
	if !status.IsOK() {
		return false, status
	}
	if certs.CertificateValidatedBy(issued[0], issued[1:], legacyCAs) {
		return false, workflow.OK()
	}

	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(opsManager.Namespace), client.MatchingLabels{"app": opsManager.SvcName()}); err != nil {
		return false, workflow.Failed(err)
	}
	wanted := appDB.GetCAConfigMapName()
	for _, pod := range pods.Items {
		if !podReady(pod) || !podMountsConfigMap(pod, wanted) {
			return true, workflow.OK()
		}
	}
	return len(pods.Items) == 0, workflow.OK()
}

func podReady(pod corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func podMountsConfigMap(pod corev1.Pod, name string) bool {
	for _, volume := range pod.Spec.Volumes {
		if volume.ConfigMap != nil && volume.ConfigMap.Name == name {
			return true
		}
	}
	return false
}

// appDBMigrationTrustStatus checks an internal AppDB of a detected migration. Multi-cluster uses the
// same certificate names and the same central read as single-cluster.
func appDBMigrationTrustStatus(ctx context.Context, c client.Reader, opsManager *omv1.MongoDBOpsManager, lastSpec *omv1.MongoDBOpsManagerSpec) workflow.Status {
	appDB := opsManager.Spec.AppDB
	if appDB == nil || !opsManager.IsInternalAppDB() || lastSpec.AppDB == nil {
		return workflow.OK()
	}
	lastSecurity := lastSpec.AppDB.GetSecurity()
	currentSecurity := appDB.GetSecurity()
	if !mdbv1.IsMigratingToManagedCertificate(lastSecurity, currentSecurity) {
		return workflow.OK()
	}

	legacyCA := ""
	if lastSecurity.TLSConfig != nil {
		legacyCA = lastSecurity.TLSConfig.CA
	}
	legacySecretName := lastSecurity.MemberCertificateSecretName(lastSpec.AppDB.Name()) + certs.OperatorGeneratedCertSuffix
	return certs.VerifyManagedCertificateMigrationTrust(ctx, c, opsManager.Namespace, certs.MigrationTrustCheck{
		Component:                      "AppDB",
		LegacyCertificateSecretName:    legacySecretName,
		LegacyCertificateIsOperatorPEM: true,
		ManagedCABundleName:            appDB.GetCAConfigMapName(),
		IssuedCertificateSecretName:    currentSecurity.MemberCertificateSecretName(appDB.Name()),
		LegacyCAConfigMapName:          legacyCA,
		LegacyCAConfigMapKey:           tlspkg.CAConfigMapKey,
		AdditionalTrustedCAsField:      "spec.applicationDatabase.security.managedCertificate.server.additionalTrustedCAs",
	})
}

// legacyOpsManagerCertificateSecretName resolves the HTTPS Secret the last successful spec used.
// It must not go through the managed getters, which describe the current spec.
func legacyOpsManagerCertificateSecretName(lastSecurity *omv1.MongoDBOpsManagerSecurity, name string) string {
	if lastSecurity == nil {
		return ""
	}
	if lastSecurity.TLS.SecretRef.Name != "" {
		return lastSecurity.TLS.SecretRef.Name
	}
	if lastSecurity.CertificatesSecretsPrefix != "" {
		return fmt.Sprintf("%s-%s-cert", lastSecurity.CertificatesSecretsPrefix, name)
	}
	return ""
}

func (r *OpsManagerReconciler) ensureBackupCertAndCA(ctx context.Context, opsManager *omv1.MongoDBOpsManager, helper *OpsManagerReconcilerHelper, log *zap.SugaredLogger) componentCertificateResult {
	enabled := opsManager.IsBackupManagedCertificateInUse()
	if !r.certManagerReadiness.Ready {
		return r.managedCertificateGateResult(mdbstatus.Backup, certs.OpsManagerPruneTargetBackup, enabled)
	}
	if !enabled {
		opsManager.Status.BackupStatus.CertificateRenewals = nil
		return componentCertificateResult{part: mdbstatus.Backup, pruneTarget: certs.OpsManagerPruneTargetBackup, status: workflow.OK()}
	}
	// make sure the operator is configured to allow the issuer the component points at.
	if err := r.certManagerReadiness.ValidateManagedCertificateConfig(&opsManager.Spec.Backup.ManagedCertificate.CertificateConfig, "spec.backup.managedCertificate.issuerRef"); err != nil {
		return r.issuerGateResult(mdbstatus.Backup, certs.OpsManagerPruneTargetBackup, err)
	}
	dnsNames, ipAddresses, err := opsManagerCertificateSANs(opsManager)
	if err != nil {
		condition := certs.IssuanceFailedCondition(err.Error())
		return componentCertificateResult{part: mdbstatus.Backup, pruneTarget: certs.OpsManagerPruneTargetBackup, status: workflow.Failed(err), condition: &condition}
	}
	for _, fqdn := range helper.BackupDaemonHeadlessFQDNs() {
		dnsNames = append(dnsNames, fqdn.hostname)
	}
	slices.Sort(dnsNames)
	config := opsManager.Spec.Backup.ManagedCertificate.DeepCopy()
	subject := config.Subject
	if subject == nil || (subject.CommonName == "" && len(subject.Organizations)+len(subject.OrganizationalUnits)+len(subject.Countries)+len(subject.Localities)+len(subject.Provinces) == 0) {
		// OM uses this subject as the issuer DN when signing query-client certificates.
		config.Subject = &mdbv1.X509Subject{CommonName: "MongoDB Queryable Backup"}
	}
	status, condition, pruneApplied := certs.EnsureServerCertificateAndCA(ctx, r.client, opsManager, config, certs.ServerCertificateOptions{
		NamingBase: opsManager.Name + "-managed-backup", SecretName: opsManager.QueryableBackupCertificateSecretName(),
		DNSNames: slices.Compact(dnsNames), IPAddresses: ipAddresses,
		CABundleName: opsManager.ManagedBackupCABundleConfigMapName(), CABundleKey: util.CaCertMMS,
		PruneTarget: certs.OpsManagerPruneTargetBackup,
		OnRenewals: func(renewals *mdbstatus.CertificateRenewalStatus) {
			opsManager.Status.BackupStatus.CertificateRenewals = renewals
		},
	}, log)
	if status.IsOK() {
		if pemStatus := r.ensureManagedQueryablePEM(ctx, opsManager, log); !pemStatus.IsOK() {
			status = pemStatus
			condition.Status = metav1.ConditionFalse
			condition.Reason = certs.ReasonIssuanceFailed
			if pemStatus.Phase() == mdbstatus.PhasePending {
				condition.Reason = certs.ReasonCertificatesIssuing
			}
			condition.Message = pemStatus.Message()
		}
	}
	return componentCertificateResult{part: mdbstatus.Backup, pruneTarget: certs.OpsManagerPruneTargetBackup, status: status, condition: &condition, managed: true, pruneApplied: pruneApplied}
}

func (r *OpsManagerReconciler) ensureManagedQueryablePEM(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) workflow.Status {
	issued := &corev1.Secret{}
	if err := r.client.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.QueryableBackupCertificateSecretName()), issued); err != nil {
		if apiErrors.IsNotFound(err) {
			return workflow.Pending("Waiting for the issued queryable-backup TLS Secret")
		}
		return workflow.Failed(err)
	}
	pair, err := tls.X509KeyPair(issued.Data[corev1.TLSCertKey], issued.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return workflow.Failed(xerrors.Errorf("invalid queryable-backup certificate/key: %w", err))
	}
	data, err := certs.VerifyTLSSecretForStatefulSet(issued.Data, certs.Options{})
	if err != nil {
		return workflow.Failed(err)
	}
	bundle := &corev1.ConfigMap{}
	if err := r.client.Get(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.ManagedBackupCABundleConfigMapName()), bundle); err != nil {
		if apiErrors.IsNotFound(err) {
			return workflow.Pending("Waiting for the queryable-backup CA bundle")
		}
		return workflow.Failed(err)
	}
	ca := bundle.Data[util.CaCertMMS]
	if strings.TrimSpace(ca) == "" {
		return workflow.Failed(xerrors.New("queryable-backup CA bundle has no mms-ca.crt"))
	}
	roots := x509.NewCertPool()
	for remaining := []byte(ca); len(strings.TrimSpace(string(remaining))) > 0; {
		block, rest := pem.Decode(remaining)
		if block == nil || block.Type != "CERTIFICATE" {
			return workflow.Failed(xerrors.New("queryable-backup CA bundle contains invalid PEM"))
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return workflow.Failed(xerrors.Errorf("invalid queryable-backup CA certificate: %w", err))
		}
		roots.AddCert(certificate)
		remaining = rest
	}
	intermediates := x509.NewCertPool()
	for _, der := range pair.Certificate[1:] {
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			return workflow.Failed(err)
		}
		intermediates.AddCert(certificate)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return workflow.Failed(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		return workflow.Failed(xerrors.Errorf("queryable-backup certificate is not trusted by its CA bundle: %w", err))
	}
	if !strings.Contains(data, ca) {
		if !strings.HasSuffix(data, "\n") {
			data += "\n"
		}
		data += ca
	}
	derived := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: opsManager.QueryableBackupTLSSecretName(), Namespace: opsManager.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.client, derived, func() error {
		derived.Type = corev1.SecretTypeOpaque
		derived.Data = map[string][]byte{"queryable.pem": []byte(data)}
		return controllerutil.SetControllerReference(opsManager, derived, r.client.Scheme())
	}); err != nil {
		return workflow.Failed(xerrors.Errorf("writing queryable-backup PEM Secret: %w", err))
	}
	log.Debugf("Prepared queryable-backup PEM Secret %s/%s", derived.Namespace, derived.Name)
	return workflow.OK()
}

func (r *OpsManagerReconciler) ensureOpsManagerCertificateAndCA(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) componentCertificateResult {
	if !r.certManagerReadiness.Ready {
		return r.managedCertificateGateResult(mdbstatus.OpsManager, certs.OpsManagerPruneTargetOM, opsManager.IsManagedCertificateEnabled())
	}
	if !opsManager.IsManagedCertificateEnabled() {
		opsManager.Status.OpsManagerStatus.CertificateRenewals = nil
		return componentCertificateResult{part: mdbstatus.OpsManager, pruneTarget: certs.OpsManagerPruneTargetOM, status: workflow.OK()}
	}
	// make sure the operator is configured to allow the issuer the component points at.
	if err := r.certManagerReadiness.ValidateManagedCertificateConfig(&opsManager.Spec.Security.ManagedCertificate.CertificateConfig, "spec.security.managedCertificate.issuerRef"); err != nil {
		return r.issuerGateResult(mdbstatus.OpsManager, certs.OpsManagerPruneTargetOM, err)
	}

	dnsNames, ipAddresses, err := opsManagerCertificateSANs(opsManager)
	if err != nil {
		condition := certs.IssuanceFailedCondition(err.Error())
		return componentCertificateResult{
			part:        mdbstatus.OpsManager,
			pruneTarget: certs.OpsManagerPruneTargetOM,
			status:      workflow.Failed(err),
			condition:   &condition,
		}
	}
	status, condition, pruneApplied := certs.EnsureServerCertificateAndCA(ctx, r.client, opsManager, opsManager.Spec.Security.ManagedCertificate, certs.ServerCertificateOptions{
		NamingBase:   opsManager.Name + "-managed-om",
		SecretName:   opsManager.TLSCertificateSecretName(),
		DNSNames:     dnsNames,
		IPAddresses:  ipAddresses,
		CABundleName: opsManager.GetOpsManagerCA(),
		CABundleKey:  util.CaCertMMS,
		PruneTarget:  certs.OpsManagerPruneTargetOM,
		OnRenewals: func(renewals *mdbstatus.CertificateRenewalStatus) {
			opsManager.Status.OpsManagerStatus.CertificateRenewals = renewals
		},
	}, log)
	return componentCertificateResult{part: mdbstatus.OpsManager, pruneTarget: certs.OpsManagerPruneTargetOM, status: status, condition: &condition, managed: true, pruneApplied: pruneApplied}
}

func opsManagerCertificateSANs(opsManager *omv1.MongoDBOpsManager) ([]string, []string, error) {
	dnsNames := []string{dns.GetServiceFQDN(opsManager.SvcName(), opsManager.Namespace, opsManager.Spec.GetClusterDomain())}
	var ipAddresses []string

	centralURL, err := url.Parse(opsManager.CentralURL())
	if err != nil {
		return nil, nil, xerrors.Errorf("invalid Ops Manager central URL: %w", err)
	}
	if centralURL.Hostname() == "" || (centralURL.Scheme != "http" && centralURL.Scheme != "https") {
		return nil, nil, xerrors.Errorf("invalid Ops Manager central URL %q: an HTTP or HTTPS URL with a host is required", opsManager.CentralURL())
	}

	if ip := net.ParseIP(centralURL.Hostname()); ip != nil {
		ipAddresses = append(ipAddresses, ip.String())
	} else {
		dnsNames = append(dnsNames, centralURL.Hostname())
	}
	// The same service names are used in each member cluster, including clusters
	// currently unavailable to the operator.
	if opsManager.Spec.MongoDBOpsManagerExternalConnectivity != nil || slices.ContainsFunc(opsManager.Spec.ClusterSpecList, func(cluster omv1.ClusterSpecOMItem) bool {
		return cluster.MongoDBOpsManagerExternalConnectivity != nil
	}) {
		dnsNames = append(dnsNames, dns.GetServiceFQDN(opsManager.ExternalSvcName(), opsManager.Namespace, opsManager.Spec.GetClusterDomain()))
	}

	slices.Sort(dnsNames)
	slices.Sort(ipAddresses)
	return slices.Compact(dnsNames), slices.Compact(ipAddresses), nil
}

func (r *OpsManagerReconciler) ensureAppDBCertAndCA(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) componentCertificateResult {
	enabled := opsManager.IsInternalAppDB() &&
		opsManager.Spec.AppDB != nil &&
		opsManager.Spec.AppDB.GetSecurity().IsManagedCertificateEnabled()
	if !r.certManagerReadiness.Ready {
		return r.managedCertificateGateResult(mdbstatus.AppDb, certs.OpsManagerPruneTargetAppDB, enabled)
	}
	if !enabled {
		opsManager.Status.AppDbStatus.CertificateRenewals = nil
		return componentCertificateResult{part: mdbstatus.AppDb, pruneTarget: certs.OpsManagerPruneTargetAppDB, status: workflow.OK()}
	}
	// make sure the operator is configured to allow the issuers the AppDB points at.
	if err := r.certManagerReadiness.ValidateManagedCertificateIssuers(opsManager.Spec.AppDB.GetSecurity(), "spec.applicationDatabase."); err != nil {
		return r.issuerGateResult(mdbstatus.AppDb, certs.OpsManagerPruneTargetAppDB, err)
	}

	helper, err := NewReadOnlyAppDBReconcilerHelper(ctx, opsManager, r.ReconcileCommonController, r.memberClustersMap, log)
	owned := false
	if err == nil {
		owned, err = r.appDBStatefulSetReadyForManagedCertificates(ctx, opsManager, helper)
	}
	if err != nil {
		message := fmt.Sprintf("Failed to prepare AppDB %s operator-managed certificates: %s", opsManager.Spec.AppDB.Name(), err)
		condition := certs.IssuanceFailedCondition(message)
		return componentCertificateResult{
			part:        mdbstatus.AppDb,
			pruneTarget: certs.OpsManagerPruneTargetAppDB,
			status:      workflow.Failed(xerrors.New(message)),
			condition:   &condition,
		}
	}
	if !owned {
		// Another controller still owns the AppDB StatefulSet and is reconciling its own
		// certificates under the same names. Preparation must not claim or release it; the
		// existing AppDB lifecycle decides when issuance is safe.
		return componentCertificateResult{part: mdbstatus.AppDb, pruneTarget: certs.OpsManagerPruneTargetAppDB, status: workflow.OK()}
	}

	opts := helper.managedCertificateOptions(opsManager)
	status, condition, pruneApplied := certs.EnsureAppDBCertificatesAndCA(ctx, r.client, opsManager, []certs.Options{opts}, log)
	return componentCertificateResult{part: mdbstatus.AppDb, pruneTarget: certs.OpsManagerPruneTargetAppDB, status: status, condition: &condition, managed: true, pruneApplied: pruneApplied}
}

// Preparation never claims StatefulSets or issues into another controller's certificate lifecycle.
func (r *OpsManagerReconciler) appDBStatefulSetReadyForManagedCertificates(ctx context.Context, opsManager *omv1.MongoDBOpsManager, helper *AppDBReconcilerHelper) (bool, error) {
	for _, memberCluster := range helper.GetHealthyMemberClusters() {
		appDBStatefulSet := &appsv1.StatefulSet{}
		err := memberCluster.Client.Get(ctx, opsManager.AppDBStatefulSetObjectKey(memberCluster.Index), appDBStatefulSet)
		if apiErrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}

		ownershipLabels := util.GetOwnershipLabels(appDBStatefulSet.Labels)
		if len(ownershipLabels) == 0 {
			if !statefulset.IsOwnedBy(appDBStatefulSet, opsManager) {
				return false, nil
			}
		} else if ownershipLabels[util.MongoDBOpsManagerResourceOwnerLabel] != opsManager.GetName() {
			return false, nil
		}
	}
	return true, nil
}

func (r *OpsManagerReconciler) managedCertificateGateResult(part mdbstatus.Part, pruneTarget string, enabled bool) componentCertificateResult {
	if !enabled {
		return componentCertificateResult{part: part, pruneTarget: pruneTarget, status: workflow.OK()}
	}

	message := r.certManagerReadiness.UnavailableMessage()
	condition := certs.IssuanceFailedCondition(message)
	return componentCertificateResult{part: part, pruneTarget: pruneTarget, status: workflow.Failed(xerrors.New(message)), condition: &condition, managed: true}
}

// issuerGateResult fails one Ops Manager component when its issuerRef points at an issuer the
// operator is not configured to allow.
func (r *OpsManagerReconciler) issuerGateResult(part mdbstatus.Part, pruneTarget string, err error) componentCertificateResult {
	condition := certs.IssuanceFailedCondition(err.Error())
	return componentCertificateResult{part: part, pruneTarget: pruneTarget, status: workflow.Failed(err), condition: &condition, managed: true}
}

func (r *OpsManagerReconciler) applyManagedCertificateResults(ctx context.Context, opsManager *omv1.MongoDBOpsManager, results []componentCertificateResult, log *zap.SugaredLogger) (reconcile.Result, bool, error) {
	if err := r.patchCertificateReadyCondition(ctx, opsManager, aggregateCertificateConditions(results)); err != nil {
		return reconcile.Result{}, false, err
	}

	var aggregateStatus workflow.Status = workflow.OK()
	blocked := false
	for _, componentResult := range results {
		aggregateStatus = aggregateStatus.Merge(componentResult.status)
		if componentResult.status.IsOK() {
			continue
		}

		blocked = true
		if _, err := r.updateStatus(ctx, opsManager, componentResult.status, log, mdbstatus.NewOMPartOption(componentResult.part)); err != nil {
			return reconcile.Result{}, true, err
		}
	}

	if !blocked {
		// The CA bundles are already published at this point, so removing the annotation cannot
		// race the prune it acknowledges. Annotations do not change the generation, so this
		// cannot invalidate the condition patch above.
		pruneApplied := pruneAnnotationFulfilled(opsManager, results)
		if status := r.removeFulfilledPruneAnnotation(ctx, opsManager, pruneApplied); !status.IsOK() {
			return reconcile.Result{}, false, xerrors.New(status.Message())
		}
		return reconcile.Result{}, false, nil
	}

	result, _ := aggregateStatus.ReconcileResult()
	return result, true, nil
}

// pruneAnnotationFulfilled reports whether the prune annotation can be removed: every requested
// component that this reconcile manages has applied the prune. Components that are not enabled
// have nothing to prune and do not hold the annotation. An annotation without any recognised
// component is left in place so a typo is not silently dropped.
func pruneAnnotationFulfilled(opsManager *omv1.MongoDBOpsManager, results []componentCertificateResult) bool {
	requested := certs.PruneRequestedTargets(opsManager.GetAnnotations()[util.PrunePreviousCAAnnotation])
	if len(requested) == 0 {
		return false
	}

	managed := map[string]bool{}
	applied := map[string]bool{}
	for _, result := range results {
		if result.pruneTarget == "" {
			continue
		}
		managed[result.pruneTarget] = managed[result.pruneTarget] || result.managed
		applied[result.pruneTarget] = applied[result.pruneTarget] || result.pruneApplied
	}

	for _, target := range requested {
		if managed[target] && !applied[target] {
			return false
		}
	}
	return true
}

func aggregateCertificateConditions(results []componentCertificateResult) *metav1.Condition {
	var messages []string
	highestSeverity := -1
	highestReason := ""

	for _, part := range []mdbstatus.Part{mdbstatus.OpsManager, mdbstatus.AppDb, mdbstatus.Backup} {
		for _, result := range results {
			if result.part != part || result.condition == nil {
				continue
			}

			if severity := certificateConditionSeverity(result.condition.Reason); severity > highestSeverity {
				highestSeverity = severity
				highestReason = result.condition.Reason
			}
			messages = append(messages, fmt.Sprintf("%s: %s", componentCertificateName(result.part), result.condition.Message))
		}
	}

	if len(messages) == 0 {
		return nil
	}

	conditionStatus := metav1.ConditionFalse
	if highestReason == certs.ReasonAllCertificatesReady {
		conditionStatus = metav1.ConditionTrue
	}

	condition := certs.CertificatesReadyCondition(conditionStatus, highestReason, strings.Join(messages, "; "))
	return &condition
}

func certificateConditionSeverity(reason string) int {
	switch reason {
	case certs.ReasonIssuanceFailed:
		return 3
	case certs.ReasonCertificatesIssuing:
		return 2
	case certs.ReasonRenewalFailed:
		return 1
	default:
		return 0
	}
}

func componentCertificateName(part mdbstatus.Part) string {
	switch part {
	case mdbstatus.OpsManager:
		return "OpsManager"
	case mdbstatus.AppDb:
		return "AppDB"
	case mdbstatus.Backup:
		return "Backup"
	default:
		return "Component"
	}
}

func (r *OpsManagerReconciler) patchCertificateReadyCondition(ctx context.Context, opsManager *omv1.MongoDBOpsManager, condition *metav1.Condition) error {
	existingOpsManager := &omv1.MongoDBOpsManager{}
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(opsManager), existingOpsManager); err != nil {
		return err
	}
	// The condition was computed from the snapshot being reconciled. If the stored resource
	// has already moved to another generation, that result does not describe the current spec
	// and must not be published as if it did. Surface a conflict so the controller requeues.
	if existingOpsManager.Generation != opsManager.Generation {
		return apiErrors.NewConflict(
			schema.GroupResource{Group: v1.SchemeGroupVersion.Group, Resource: "mongodbopsmanagers"},
			opsManager.Name,
			xerrors.Errorf("MongoDBOpsManager generation changed from %d to %d while preparing certificates; retrying", opsManager.Generation, existingOpsManager.Generation))
	}
	base := existingOpsManager.DeepCopy()

	if condition == nil {
		meta.RemoveStatusCondition(&existingOpsManager.Status.Conditions, certs.ConditionCertificatesReady)
	} else {
		// The guard above pins the observed generation to the one this result was computed for.
		existingOpsManager.SetStatusCondition(*condition)
	}
	copyCertificateRenewals(opsManager, existingOpsManager)

	if reflect.DeepEqual(base.Status, existingOpsManager.Status) {
		return nil
	}

	// Optimistic locking makes a spec/status change between the Get and this Patch surface as
	// a conflict instead of a merge that silently replaces the whole conditions array. That
	// protects unrelated conditions written by another actor and prevents the condition from
	// describing a generation newer than the one actually reconciled.
	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	if err := r.client.Status().Patch(ctx, existingOpsManager, patch); err != nil {
		return err
	}
	opsManager.Status.Conditions = existingOpsManager.Status.Conditions
	return nil
}

// copyCertificateRenewals copies the renewal status prepared in this reconcile onto the stored
// resource, so it is persisted with the CertificatesReady condition. A component status patch
// replaces the whole in-memory resource with the stored one, so renewals left for the component's
// own status update are lost when another component's status is written first. A component status
// that does not exist yet is skipped because the schema requires its phase; a later reconcile
// persists its renewals.
func copyCertificateRenewals(from, to *omv1.MongoDBOpsManager) {
	if to.Status.OpsManagerStatus.Phase != "" {
		to.Status.OpsManagerStatus.CertificateRenewals = from.Status.OpsManagerStatus.CertificateRenewals
	}
	if to.Status.AppDbStatus.Phase != "" {
		to.Status.AppDbStatus.CertificateRenewals = from.Status.AppDbStatus.CertificateRenewals
	}
	if to.Status.BackupStatus.Phase != "" {
		to.Status.BackupStatus.CertificateRenewals = from.Status.BackupStatus.CertificateRenewals
	}
}

// ensureSharedGlobalResources ensures that resources that are shared across watched namespaces (e.g. secrets) are in sync
func ensureSharedGlobalResources(ctx context.Context, secretGetUpdaterCreator secret.GetUpdateCreator, opsManager *omv1.MongoDBOpsManager) error {
	operatorNamespace := env.ReadOrPanic(util.CurrentNamespace) // nolint:forbidigo
	if operatorNamespace == opsManager.Namespace {
		// nothing to sync, OM runs in the same namespace as the operator
		return nil
	}

	if imagePullSecretsName, found := env.Read(util.ImagePullSecrets); found { // nolint:forbidigo
		imagePullSecrets, err := secretGetUpdaterCreator.GetSecret(ctx, kube.ObjectKey(operatorNamespace, imagePullSecretsName))
		if err != nil {
			return err
		}

		omNsSecret := secret.Builder().
			SetName(imagePullSecretsName).
			SetNamespace(opsManager.Namespace).
			SetByteData(imagePullSecrets.Data).
			Build()
		omNsSecret.Type = imagePullSecrets.Type
		if err := createOrUpdateSecretIfNotFound(ctx, secretGetUpdaterCreator, omNsSecret); err != nil {
			return err
		}
	}

	return nil
}

// createOrUpdateSecretIfNotFound creates the given secret if it does not exist.
func createOrUpdateSecretIfNotFound(ctx context.Context, secretGetUpdaterCreator secret.GetUpdateCreator, desiredSecret corev1.Secret) error {
	_, err := secretGetUpdaterCreator.GetSecret(ctx, kube.ObjectKey(desiredSecret.Namespace, desiredSecret.Name))
	if err != nil {
		if secret.SecretNotExist(err) {
			return secret.CreateOrUpdate(ctx, secretGetUpdaterCreator, desiredSecret)
		}
		return xerrors.Errorf("error getting secret %s/%s: %w", desiredSecret.Namespace, desiredSecret.Name, err)
	}
	return nil
}

func (r *OpsManagerReconciler) reconcileOpsManager(ctx context.Context, reconcilerHelper *OpsManagerReconcilerHelper, opsManager *omv1.MongoDBOpsManager, appDBConfig *AppDBConfig, initOpsManagerImage, opsManagerImage string, log *zap.SugaredLogger) (workflow.Status, api.OpsManagerAdmin) {
	var genKeySecretMap map[string][]byte
	var err error
	if genKeySecretMap, err = r.ensureGenKeyInOperatorCluster(ctx, opsManager, log); err != nil {
		return workflow.Failed(xerrors.Errorf("error in ensureGenKeyInOperatorCluster: %w", err)), nil
	}

	for _, memberCluster := range reconcilerHelper.getHealthyMemberClusters() {
		if err := r.ensureAppDBConnectionStringInMemberCluster(ctx, opsManager, appDBConfig.ConnectionString, memberCluster, log); err != nil {
			return workflow.Failed(xerrors.Errorf("error ensuring AppDB connection string in cluster %s: %w", memberCluster.Name, err)), nil
		}
	}

	if err := r.replicateGenKeyInMemberClusters(ctx, reconcilerHelper, genKeySecretMap); err != nil {
		return workflow.Failed(xerrors.Errorf("error in replicateGenKeyInMemberClusters: %w", err)), nil
	}

	if err := r.replicateTLSCAInMemberClusters(ctx, reconcilerHelper); err != nil {
		return workflow.Failed(xerrors.Errorf("error in replicateTLSCAInMemberClusters: %w", err)), nil
	}

	if err := r.replicateAppDBTLSCAInMemberClusters(ctx, reconcilerHelper, appDBConfig); err != nil {
		return workflow.Failed(xerrors.Errorf("error in replicateAppDBTLSCAInMemberClusters: %w", err)), nil
	}

	if err := r.replicateKMIPCAInMemberClusters(ctx, reconcilerHelper); err != nil {
		return workflow.Failed(xerrors.Errorf("error in replicateKMIPCAInMemberClusters: %w", err)), nil
	}

	if err := r.replicateQueryableBackupTLSSecretInMemberClusters(ctx, reconcilerHelper); err != nil {
		return workflow.Failed(xerrors.Errorf("error in replicateQueryableBackupTLSSecretInMemberClusters: %w", err)), nil
	}

	if err := r.replicateLogBackInMemberClusters(ctx, reconcilerHelper); err != nil {
		return workflow.Failed(xerrors.Errorf("error in replicateQueryableBackupTLSSecretInMemberClusters: %w", err)), nil
	}

	// An old Backup Daemon running against a newer Ops Manager shuts itself down on the version mismatch. The StatefulSet then
	// can't replace its not ready pod (https://github.com/kubernetes/kubernetes/issues/67250), so the daemon is stopped, and
	// waited for, before Ops Manager is rolled.
	backupDaemonStopped, err := r.stopBackupDaemonIfNeeded(ctx, reconcilerHelper)
	if err != nil {
		return workflow.Failed(err), nil
	}
	if !backupDaemonStopped {
		return workflow.Pending("Waiting for the Backup Daemon to stop before upgrading Ops Manager"), nil
	}

	// Prepare Ops Manager StatefulSets in parallel in all member clusters
	var workflowStatus workflow.Status = workflow.OK()
	for _, memberCluster := range reconcilerHelper.getHealthyMemberClusters() {
		mutatedSts, err := r.createOpsManagerStatefulsetInMemberCluster(ctx, reconcilerHelper, appDBConfig, memberCluster, initOpsManagerImage, opsManagerImage, log)
		if err != nil {
			return workflow.Failed(xerrors.Errorf("error creating Ops Manager statefulset in member cluster %s: %w", memberCluster.Name, err)), nil
		}

		expectedGeneration := mutatedSts.GetGeneration()
		statefulsetStatus := statefulset.GetStatefulSetStatus(ctx, opsManager.Namespace, reconcilerHelper.OpsManagerStatefulSetNameForMemberCluster(memberCluster), expectedGeneration, memberCluster.Client)
		workflowStatus = workflowStatus.Merge(statefulsetStatus)
	}

	// wait for all statefulsets to become ready
	if !workflowStatus.IsOK() {
		return workflowStatus, nil
	}

	opsManagerURL := opsManager.CentralURL()

	// 3. Prepare Ops Manager (ensure the first user is created and public API key saved to secret)
	var omAdmin api.OpsManagerAdmin
	var status workflow.Status
	if status, omAdmin = r.prepareOpsManager(ctx, opsManager, opsManagerURL, log); !status.IsOK() {
		return status, nil
	}

	// 4. Trigger agents upgrade if necessary
	if err := triggerOmChangedEventIfNeeded(ctx, opsManager, r.client, r.defaultArchitecture, log); err != nil {
		log.Warn("Not triggering an Ops Manager version changed event: %s", err)
	}

	statusOptions := []mdbstatus.Option{mdbstatus.NewOMPartOption(mdbstatus.OpsManager), mdbstatus.NewBaseUrlOption(opsManagerURL)}
	if _, err := r.updateStatus(ctx, opsManager, workflow.OK(), log, statusOptions...); err != nil {
		return workflow.Failed(err), nil
	}

	return status, omAdmin
}

// triggerOmChangedEventIfNeeded triggers upgrade process for all the MongoDB agents in the system if the major/minor version upgrade
// happened for Ops Manager
func triggerOmChangedEventIfNeeded(ctx context.Context, opsManager *omv1.MongoDBOpsManager, c kubernetesClient.Client, defaultArchitecture architectures.DefaultArchitecture, log *zap.SugaredLogger) error {
	if opsManager.Spec.Version == opsManager.Status.OpsManagerStatus.Version || opsManager.Status.OpsManagerStatus.Version == "" {
		return nil
	}
	newVersion, err := versionutil.StringToSemverVersion(opsManager.Spec.Version)
	if err != nil {
		return xerrors.Errorf("failed to parse Ops Manager version %s: %w", opsManager.Spec.Version, err)
	}
	oldVersion, err := versionutil.StringToSemverVersion(opsManager.Status.OpsManagerStatus.Version)
	if err != nil {
		return xerrors.Errorf("failed to parse Ops Manager status version %s: %w", opsManager.Status.OpsManagerStatus.Version, err)
	}
	if newVersion.Major != oldVersion.Major || newVersion.Minor != oldVersion.Minor {
		log.Infof("Ops Manager version has upgraded from %s to %s - scheduling the upgrade for all the Agents in the system", oldVersion, newVersion)
		if architectures.IsRunningStaticArchitecture(opsManager.Annotations, defaultArchitecture) {
			mdbList := &mdbv1.MongoDBList{}
			err := c.List(ctx, mdbList)
			if err != nil {
				return err
			}
			for _, m := range mdbList.Items {
				OmUpdateChannel <- event.GenericEvent{Object: &m}
			}

			multiList := &mdbmulti.MongoDBMultiClusterList{}
			err = c.List(ctx, multiList)
			if err != nil {
				return err
			}
			for _, m := range multiList.Items {
				OmUpdateChannel <- event.GenericEvent{Object: &m}
			}

		} else {
			// This is a noop in static-architecture world
			agents.ScheduleUpgrade()
		}
	}

	return nil
}

// stopBackupDaemonIfNeeded stops the Backup Daemon when the Ops Manager version changes: the StatefulSet is scaled down
// and its pods are deleted, as scaling down to 0 does not terminate the pods if all of them are in an unhealthy state.
// The normal reconcile process starts the Backup Daemon again once Ops Manager is upgraded.
// It returns false while Backup Daemon pods are still around in any member cluster.
func (r *OpsManagerReconciler) stopBackupDaemonIfNeeded(ctx context.Context, reconcileHelper *OpsManagerReconcilerHelper) (bool, error) {
	opsManager := reconcileHelper.opsManager
	if opsManager.Spec.Version == opsManager.Status.OpsManagerStatus.Version || opsManager.Status.OpsManagerStatus.Version == "" {
		return true, nil
	}

	stopped := true
	for _, memberCluster := range reconcileHelper.getHealthyMemberClusters() {
		if _, err := r.scaleStatefulSet(ctx, opsManager.Namespace, reconcileHelper.BackupDaemonStatefulSetNameForMemberCluster(memberCluster), 0, memberCluster.Client); client.IgnoreNotFound(err) != nil {
			return false, err
		}

		podLabels := map[string]string{
			"app": reconcileHelper.BackupDaemonHeadlessServiceNameForMemberCluster(memberCluster),
		}
		cleanupOptions := mdbv1.MongodbCleanUpOptions{Namespace: opsManager.Namespace, Labels: podLabels}
		if err := memberCluster.Client.DeleteAllOf(ctx, &corev1.Pod{}, &cleanupOptions); client.IgnoreNotFound(err) != nil {
			return false, err
		}

		pods := corev1.PodList{}
		if err := memberCluster.Client.List(ctx, &pods, client.InNamespace(opsManager.Namespace), client.MatchingLabels(podLabels)); err != nil {
			return false, err
		}

		if len(pods.Items) != 0 {
			stopped = false
		}
	}

	return stopped, nil
}

// updateBackupStatus re-applies the backup validation warnings before patching, because
// every status patch decodes the stored resource into opsManager and drops in-memory warnings.
func (r *OpsManagerReconciler) updateBackupStatus(ctx context.Context, opsManager *omv1.MongoDBOpsManager, st workflow.Status, log *zap.SugaredLogger) (reconcile.Result, error) {
	backupStatusPartOption := mdbstatus.NewOMPartOption(mdbstatus.Backup)
	opsManager.SetWarnings(opsManager.ValidationWarnings(mdbstatus.Backup), backupStatusPartOption)
	return r.updateStatus(ctx, opsManager, st, log, backupStatusPartOption)
}

func (r *OpsManagerReconciler) reconcileBackupDaemon(ctx context.Context, reconcilerHelper *OpsManagerReconcilerHelper, opsManager *omv1.MongoDBOpsManager, omAdmin api.OpsManagerAdmin, appDBConfig *AppDBConfig, initOpsManagerImage, opsManagerImage string, log *zap.SugaredLogger) workflow.Status {
	// If backup is not enabled, we check whether it is still configured in OM to update the status.
	if !opsManager.Spec.Backup.Enabled {
		var backupStatus workflow.Status = workflow.Disabled()

		for _, fqdn := range reconcilerHelper.BackupDaemonHeadlessFQDNs() {
			// In case there is a backup daemon running still, while backup is not enabled, we check whether it is still configured in OM.
			// We're keeping the `Running` status if still configured and marking it as `Disabled` otherwise.
			backupStatus = workflow.OK()
			_, err := omAdmin.ReadDaemonConfig(ctx, fqdn.hostname, util.PvcMountPathHeadDb)
			if apierror.NewNonNil(err).ErrorBackupDaemonConfigIsNotFound() || errors.Is(err, syscall.ECONNREFUSED) {
				backupStatus = workflow.Disabled()
				break
			}
		}

		if _, err := r.updateBackupStatus(ctx, opsManager, backupStatus, log); err != nil {
			return workflow.Failed(err)
		}

		return backupStatus
	}

	var workflowStatus workflow.Status = workflow.OK()
	for _, memberCluster := range reconcilerHelper.getHealthyMemberClusters() {
		// Prepare Backup Daemon StatefulSet (create and wait)
		mutatedSts, err := r.createBackupDaemonStatefulset(ctx, reconcilerHelper, appDBConfig, memberCluster, initOpsManagerImage, opsManagerImage, log)
		if err != nil {
			// Check if it is a k8s error or a custom one
			if statefulSetIsRecreatingError, ok := errors.AsType[create.StatefulSetIsRecreating](err); ok {
				return workflow.Pending("%s", statefulSetIsRecreatingError.Error()).Requeue()
			}

			return workflow.Failed(xerrors.Errorf("error creating Backup Daemon statefulset in member cluster %s: %w", memberCluster.Name, err))
		}

		expectedGeneration := mutatedSts.GetGeneration()
		stsStatus := statefulset.GetStatefulSetStatus(ctx, opsManager.Namespace, reconcilerHelper.BackupDaemonStatefulSetNameForMemberCluster(memberCluster), expectedGeneration, memberCluster.Client)
		workflowStatus = workflowStatus.Merge(stsStatus)
	}

	// Configure Backup using API
	if status := r.prepareBackupInOpsManager(ctx, reconcilerHelper, opsManager, omAdmin, appDBConfig, log); !status.IsOK() {
		return status
	}

	// StatefulSet will reach ready state eventually once backup has been configured in Ops Manager.
	// Wait for all statefulsets to become ready
	if !workflowStatus.IsOK() {
		return workflowStatus
	}

	if _, err := r.updateBackupStatus(ctx, opsManager, workflow.OK(), log); err != nil {
		return workflow.Failed(err)
	}

	return workflow.OK()
}

// readOpsManagerResource reads Ops Manager Custom resource into pointer provided
func (r *OpsManagerReconciler) readOpsManagerResource(ctx context.Context, request reconcile.Request, ref *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (reconcile.Result, error) {
	if result, err := r.GetResource(ctx, request, ref, log); err != nil {
		return result, err
	}
	// Reset warnings so that they are not stale, will populate accurate warnings in reconciliation
	ref.SetWarnings([]mdbstatus.Warning{}, mdbstatus.NewOMPartOption(mdbstatus.OpsManager), mdbstatus.NewOMPartOption(mdbstatus.AppDb), mdbstatus.NewOMPartOption(mdbstatus.Backup))
	return reconcile.Result{}, nil
}

// ensureAppDBConnectionString ensures that the AppDB Connection String exists in a secret.
func (r *OpsManagerReconciler) ensureAppDBConnectionStringInMemberCluster(ctx context.Context, opsManager *omv1.MongoDBOpsManager, computedConnectionString string, memberCluster multicluster.MemberCluster, log *zap.SugaredLogger) error {
	opsManagerSecretPath := r.VaultClient.OpsManagerSecretPathOrEmpty()

	_, err := memberCluster.SecretClient.ReadSecret(ctx, kube.ObjectKey(opsManager.Namespace, opsManager.AppDBMongoConnectionStringSecretName()), opsManagerSecretPath)
	if err != nil {
		if secret.SecretNotExist(err) {
			log.Debugf("AppDB connection string secret was not found in cluster %s, creating %s now", memberCluster.Name, kube.ObjectKey(opsManager.Namespace, opsManager.AppDBMongoConnectionStringSecretName()))
			// assume the secret was not found, need to create it

			connectionStringSecret := secret.Builder().
				SetName(opsManager.AppDBMongoConnectionStringSecretName()).
				SetNamespace(opsManager.Namespace).
				SetField(util.AppDbConnectionStringKey, computedConnectionString).
				Build()

			return memberCluster.SecretClient.PutSecret(ctx, connectionStringSecret, opsManagerSecretPath)
		}
		log.Warnf("Error getting connection string secret: %s", err)
		return err
	}

	connectionStringSecretData := map[string]string{
		util.AppDbConnectionStringKey: computedConnectionString,
	}
	connectionStringSecret := secret.Builder().
		SetName(opsManager.AppDBMongoConnectionStringSecretName()).
		SetNamespace(opsManager.Namespace).
		SetStringMapToData(connectionStringSecretData).Build()
	log.Debugf("Connection string secret already exists, updating %s", kube.ObjectKey(opsManager.Namespace, opsManager.AppDBMongoConnectionStringSecretName()))
	return memberCluster.SecretClient.PutSecret(ctx, connectionStringSecret, opsManagerSecretPath)
}

func hashConnectionString(connectionString string) string {
	bytes := []byte(connectionString)
	hashBytes := sha256.Sum256(bytes)
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(hashBytes[:])
}

func (r *OpsManagerReconciler) createOpsManagerStatefulsetInMemberCluster(ctx context.Context, reconcilerHelper *OpsManagerReconcilerHelper, appDBConfig *AppDBConfig, memberCluster multicluster.MemberCluster, initOpsManagerImage, opsManagerImage string, log *zap.SugaredLogger) (*appsv1.StatefulSet, error) {
	opsManager := reconcilerHelper.opsManager

	r.ensureConfiguration(reconcilerHelper, appDBConfig, log)

	var vaultConfig vault.VaultConfiguration
	if r.VaultClient != nil {
		vaultConfig = r.VaultClient.VaultConfig
	}

	debugPort, err := opsManager.Spec.DebugPort()
	if err != nil {
		log.Debugf("Error while retrieving debug port for Ops Manager: %s", err)
	}

	clusterSpecItem := reconcilerHelper.getClusterSpecOMItem(memberCluster.Name)
	sts, err := construct.OpsManagerStatefulSet(ctx, r.SecretClient, opsManager, memberCluster, log,
		construct.WithInitOpsManagerImage(initOpsManagerImage),
		construct.WithOpsManagerImage(opsManagerImage),
		construct.WithConnectionStringHash(hashConnectionString(appDBConfig.ConnectionString)),
		construct.WithVaultConfig(vaultConfig),
		construct.WithKmipConfig(ctx, opsManager, r.client, log),
		construct.WithStsOverride(clusterSpecItem.GetStatefulSetSpecOverride()),
		construct.WithReplicas(reconcilerHelper.OpsManagerMembersForMemberCluster(memberCluster)),
		construct.WithDebugPort(debugPort),
		construct.WithOMDefaultArchitecture(r.defaultArchitecture),
		construct.WithAppDBTLSCAConfigMapName(appDBConfig.CAConfigMapName),
		construct.WithAppDBCABundleHash(appDBConfig.CABundleHash),
	)
	if err != nil {
		return nil, xerrors.Errorf("error building OpsManager stateful set: %w", err)
	}

	return create.OpsManagerInKubernetes(ctx, memberCluster, opsManager, sts, log)
}

func AddOpsManagerController(
	ctx context.Context,
	mgr manager.Manager,
	memberClustersMap map[string]cluster.Cluster,
	imageUrls images.ImageUrls,
	initDatabaseVersion,
	initOpsManagerImageVersion string,
	defaultArchitecture architectures.DefaultArchitecture,
	defaultImageType architectures.ImageType,
	allowedIssuers certs.AllowedIssuers,
) error {
	// make sure cert-manager resources are registered and operator has authz to access them, before
	// registering watches or doing anything with cert-manager resources.
	certManagerReadiness := certs.CertManagerReady(ctx, kubernetesClient.NewClient(mgr.GetClient()), mgr.GetRESTMapper(), GetWatchedNamespace(), allowedIssuers)

	reconciler := NewOpsManagerReconciler(ctx, mgr.GetClient(), multicluster.ClustersMapToClientMap(memberClustersMap), imageUrls, initDatabaseVersion, initOpsManagerImageVersion, defaultArchitecture, defaultImageType, om.NewOpsManagerConnection, &api.DefaultInitializer{}, api.NewOmAdmin)
	reconciler.certManagerReadiness = certManagerReadiness
	c, err := controller.New(util.MongoDbOpsManagerController, mgr, controller.Options{Reconciler: reconciler, MaxConcurrentReconciles: env.ReadIntOrDefault(util.MaxConcurrentReconcilesEnv, 1)}) // nolint:forbidigo
	if err != nil {
		return err
	}

	// Deletion is reconciled through the finalizer like any other lifecycle transition; the Delete
	// event must not run cleanup out-of-band.
	if err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &omv1.MongoDBOpsManager{}, &handler.EnqueueRequestForObject{}, watch.PredicatesForOpsManager())); err != nil {
		return err
	}

	// watch the Secrets and ConfigMaps referenced by Ops Manager resources (API keys, TLS/CA bundles, backup credentials)
	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &corev1.Secret{},
		&watch.ResourcesHandler{ResourceType: watch.Secret, ResourceWatcher: reconciler.resourceWatcher}))
	if err != nil {
		return err
	}

	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &corev1.ConfigMap{},
		&watch.ResourcesHandler{ResourceType: watch.ConfigMap, ResourceWatcher: reconciler.resourceWatcher}))
	if err != nil {
		return err
	}

	if err = reconciler.watchManagedCertificates(c, mgr); err != nil {
		return err
	}

	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &mdbv1.MongoDB{},
		&watch.ResourcesHandler{ResourceType: watch.MongoDB, ResourceWatcher: reconciler.resourceWatcher}))
	if err != nil {
		return err
	}

	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &mdbmulti.MongoDBMultiCluster{},
		&watch.ResourcesHandler{ResourceType: watch.MongoDBMultiCluster, ResourceWatcher: reconciler.resourceWatcher}))
	if err != nil {
		return err
	}

	// if vault secret backend is enabled watch for Vault secret change and trigger reconcile
	if vault.IsVaultSecretBackend() {
		eventChannel := make(chan event.GenericEvent)
		go vaultwatcher.WatchSecretChangeForOM(ctx, zap.S(), eventChannel, reconciler.client, reconciler.VaultClient)

		err = c.Watch(source.Channel[client.Object](eventChannel, &handler.EnqueueRequestForObject{}))
		if err != nil {
			zap.S().Errorf("Failed to watch for vault secret changes: %v", err)
		}
	}
	for clusterName, memberCluster := range memberClustersMap {
		err = c.Watch(source.Kind[client.Object](memberCluster.GetCache(), &appsv1.StatefulSet{}, &khandler.EnqueueRequestForOwnerMultiCluster{}, watch.PredicatesForMultiStatefulSet()))
		if err != nil {
			return xerrors.Errorf("failed to set AppDB StatefulSet watch on member cluster %s: %w", clusterName, err)
		}
	}

	err = c.Watch(
		source.Kind[client.Object](mgr.GetCache(), &appsv1.StatefulSet{},
			handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &omv1.MongoDBOpsManager{}, handler.OnlyControllerOwner()),
			watch.PredicatesForOpsManagerStatefulSet()))
	if err != nil {
		return err
	}

	zap.S().Infof("Registered controller %s", util.MongoDbOpsManagerController)
	return nil
}

// watchManagedCertificates re-triggers the owning Ops Manager when cert-manager issues, renews or
// fails a Certificate created for it.
func (r *OpsManagerReconciler) watchManagedCertificates(c controller.Controller, mgr manager.Manager) error {
	if !r.certManagerReadiness.Ready {
		zap.S().Info("Operator is not configured to use cert-manager integration for MongoDBOpsManager (either cert-manager CRDs are not installed or operator doesn't have appropriate authz). Operator managed certificate feature will not work.")
		return nil
	}
	return c.Watch(source.Kind[client.Object](mgr.GetCache(), &certmanagerv1.Certificate{},
		handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &omv1.MongoDBOpsManager{}, handler.OnlyControllerOwner())))
}

// ensureConfiguration makes sure the mandatory configuration is specified.
func (r *OpsManagerReconciler) ensureConfiguration(reconcilerHelper *OpsManagerReconcilerHelper, appDBConfig *AppDBConfig, log *zap.SugaredLogger) {
	// update the central URL
	setConfigProperty(reconcilerHelper.opsManager, util.MmsCentralUrlPropKey, reconcilerHelper.opsManager.CentralURL(), log)

	if appDBConfig.IsTLSEnabled {
		setConfigProperty(reconcilerHelper.opsManager, util.MmsMongoSSL, "true", log)
	}

	if appDBConfig.CAConfigMapName != "" {
		setConfigProperty(reconcilerHelper.opsManager, util.MmsMongoCA, omv1.GetAppDBCaPemPath(), log)
	}

	// override the versions directory (defaults to "/opt/mongodb/mms/mongodb-releases/")
	setConfigProperty(reconcilerHelper.opsManager, util.MmsVersionsDirectory, "/mongodb-ops-manager/mongodb-releases/", log)

	// feature controls will always be enabled
	setConfigProperty(reconcilerHelper.opsManager, util.MmsFeatureControls, "true", log)

	if reconcilerHelper.opsManager.IsQueryableBackupTLSConfigured() {
		setConfigProperty(reconcilerHelper.opsManager, util.BrsQueryablePem, "/certs/queryable.pem", log)
	}
}

// createBackupDaemonStatefulset creates a StatefulSet for backup daemon and waits shortly until it's started
// Note, that the idea of creating two statefulsets for Ops Manager and Backup Daemon in parallel hasn't worked out
// as the daemon in this case just hangs silently (in practice it's ok to start it in ~1 min after start of OM though
// we will just start them sequentially)
func (r *OpsManagerReconciler) createBackupDaemonStatefulset(ctx context.Context, reconcilerHelper *OpsManagerReconcilerHelper, appDBConfig *AppDBConfig, memberCluster multicluster.MemberCluster, initOpsManagerImage, opsManagerImage string, log *zap.SugaredLogger) (*appsv1.StatefulSet, error) {
	if err := r.ensureAppDBConnectionStringInMemberCluster(ctx, reconcilerHelper.opsManager, appDBConfig.ConnectionString, memberCluster, log); err != nil {
		return nil, xerrors.Errorf("error ensuring AppDB connection string in cluster %s: %w", memberCluster.Name, err)
	}

	r.ensureConfiguration(reconcilerHelper, appDBConfig, log)

	var vaultConfig vault.VaultConfiguration
	if r.VaultClient != nil {
		vaultConfig = r.VaultClient.VaultConfig
	}

	clusterSpecItem := reconcilerHelper.getClusterSpecOMItem(memberCluster.Name)
	sts, err := construct.BackupDaemonStatefulSet(ctx, r.SecretClient, reconcilerHelper.opsManager, memberCluster, log,
		construct.WithInitOpsManagerImage(initOpsManagerImage),
		construct.WithOpsManagerImage(opsManagerImage),
		construct.WithConnectionStringHash(hashConnectionString(appDBConfig.ConnectionString)),
		construct.WithVaultConfig(vaultConfig),
		construct.WithKmipConfig(ctx, reconcilerHelper.opsManager, r.client, log),
		construct.WithStsOverride(clusterSpecItem.GetBackupStatefulSetSpecOverride()),
		construct.WithReplicas(reconcilerHelper.BackupDaemonMembersForMemberCluster(memberCluster)),
		construct.WithOMDefaultArchitecture(r.defaultArchitecture),
		construct.WithAppDBTLSCAConfigMapName(appDBConfig.CAConfigMapName),
		construct.WithAppDBCABundleHash(appDBConfig.CABundleHash),
	)
	if err != nil {
		return nil, xerrors.Errorf("error building stateful set: %w", err)
	}

	mutatedSts, err := create.BackupDaemonInKubernetes(ctx, memberCluster.Client, reconcilerHelper.opsManager, sts, log)
	if err != nil {
		return nil, xerrors.Errorf("error creating Backup Daemon stateful set: %w", err)
	}

	return mutatedSts, nil
}

func (r *OpsManagerReconciler) configureWatchersForDynamicResources(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) {
	// The order matters here, since appDB and opsManager share the same reconcile ObjectKey being opsmanager crd
	// That means we need to remove first, which SetupCommonWatchers or RemoveDependentWatchedResources does, then register additional watches
	if opsManager.IsInternalAppDB() {
		r.SetupCommonWatchers(opsManager.Spec.AppDB, nil, nil, opsManager.Spec.AppDB.GetName())
	} else {
		r.resourceWatcher.RemoveDependentWatchedResources(opsManager.ObjectKey())

		watchedType := watch.MongoDB
		if opsManager.Spec.ExternalAppDBRef.Kind == omv1.ExternalAppDBRefKindMongoDBMultiCluster {
			watchedType = watch.MongoDBMultiCluster
		}

		r.resourceWatcher.AddWatchedResourceIfNotAdded(opsManager.Spec.ExternalAppDBRef.Name, opsManager.Namespace, watchedType, kube.ObjectKeyFromApiObject(opsManager))
	}

	if opsManager.IsTLSEnabled() {
		r.resourceWatcher.RegisterWatchedTLSResources(opsManager.ObjectKey(), opsManager.GetOpsManagerCA(), []string{opsManager.TLSCertificateSecretName()})
	}
	if opsManager.IsBackupManagedCertificateInUse() {
		r.resourceWatcher.RegisterWatchedTLSResources(opsManager.ObjectKey(), opsManager.ManagedBackupCABundleConfigMapName(), []string{opsManager.QueryableBackupCertificateSecretName(), opsManager.QueryableBackupTLSSecretName()})
	}

	registerCA := func(ref mdbv1.CARef) {
		resourceType := watch.ConfigMap
		if ref.Kind == "Secret" {
			resourceType = watch.Secret
		}
		r.resourceWatcher.AddWatchedResourceIfNotAdded(ref.Name, opsManager.Namespace, resourceType, opsManager.ObjectKey())
	}
	if opsManager.IsManagedCertificateEnabled() {
		cfg := opsManager.Spec.Security.ManagedCertificate
		if cfg.CA != nil {
			registerCA(*cfg.CA)
		}
		for _, ref := range cfg.AdditionalTrustedCAs {
			registerCA(ref)
		}
	}
	if opsManager.Spec.AppDB != nil {
		for _, ref := range opsManager.Spec.AppDB.GetSecurity().ManagedCertificateCARefs() {
			registerCA(ref)
		}
	}
	if opsManager.IsBackupManagedCertificateInUse() {
		cfg := opsManager.Spec.Backup.ManagedCertificate
		if cfg.CA != nil {
			registerCA(*cfg.CA)
		}
		for _, ref := range cfg.AdditionalTrustedCAs {
			registerCA(ref)
		}
	}

	r.watchMongoDBResourcesReferencedByBackup(ctx, opsManager, log)
	r.watchLicenseSecrets(opsManager)
}

func (r *OpsManagerReconciler) watchLicenseSecrets(opsManager *omv1.MongoDBOpsManager) {
	spec := opsManager.Spec.License
	if spec == nil {
		return
	}
	key := kube.ObjectKeyFromApiObject(opsManager)
	watchSecret := func(name string) {
		r.resourceWatcher.AddWatchedResourceIfNotAdded(name, opsManager.Namespace, watch.Secret, key)
	}
	if spec.LicenseProvided() {
		watchSecret(spec.SecretRef.Name)
	}
	for _, entry := range spec.ReleasedLicenses {
		watchSecret(entry.SecretRef.Name)
	}
}

func (r *OpsManagerReconciler) watchMongoDBResourcesReferencedByKmip(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) {
	if !opsManager.Spec.IsKmipEnabled() {
		return
	}

	mdbList := &mdbv1.MongoDBList{}
	err := r.client.List(ctx, mdbList)
	if err != nil {
		log.Warnf("failed to fetch MongoDBList from Kubernetes: %v", err)
	}

	for _, m := range mdbList.Items {
		if m.Spec.Backup != nil && m.Spec.Backup.IsKmipEnabled() {
			r.resourceWatcher.AddWatchedResourceIfNotAdded(
				m.Name,
				m.Namespace,
				watch.MongoDB,
				kube.ObjectKeyFromApiObject(opsManager))

			r.resourceWatcher.AddWatchedResourceIfNotAdded(
				m.Spec.Backup.Encryption.Kmip.Client.ClientCertificateSecretName(m.GetName()),
				opsManager.Namespace,
				watch.Secret,
				kube.ObjectKeyFromApiObject(opsManager))

			r.resourceWatcher.AddWatchedResourceIfNotAdded(
				m.Spec.Backup.Encryption.Kmip.Client.ClientCertificatePasswordSecretName(m.GetName()),
				opsManager.Namespace,
				watch.Secret,
				kube.ObjectKeyFromApiObject(opsManager))
		}
	}
}

func (r *OpsManagerReconciler) watchCaReferencedByKmip(opsManager *omv1.MongoDBOpsManager) {
	if !opsManager.Spec.IsKmipEnabled() {
		return
	}

	r.resourceWatcher.AddWatchedResourceIfNotAdded(
		opsManager.Spec.Backup.Encryption.Kmip.Server.CA,
		opsManager.Namespace,
		watch.ConfigMap,
		kube.ObjectKeyFromApiObject(opsManager))
}

func (r *OpsManagerReconciler) watchMongoDBResourcesReferencedByBackup(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) {
	if !opsManager.Spec.Backup.Enabled {
		return
	}

	// watch mongodb resources for oplog
	oplogs := opsManager.Spec.Backup.OplogStoreConfigs
	for _, oplogConfig := range oplogs {
		r.resourceWatcher.AddWatchedResourceIfNotAdded(
			oplogConfig.MongoDBResourceRef.Name,
			opsManager.Namespace,
			watch.MongoDB,
			kube.ObjectKeyFromApiObject(opsManager),
		)
	}

	// watch mongodb resources for block stores
	blockstores := opsManager.Spec.Backup.BlockStoreConfigs
	for _, blockStoreConfig := range blockstores {
		r.resourceWatcher.AddWatchedResourceIfNotAdded(
			blockStoreConfig.MongoDBResourceRef.Name,
			opsManager.Namespace,
			watch.MongoDB,
			kube.ObjectKeyFromApiObject(opsManager),
		)
	}

	// watch mongodb resources for s3 stores
	s3Stores := opsManager.Spec.Backup.S3Configs
	for _, s3StoreConfig := range s3Stores {
		// If S3StoreConfig doesn't have mongodb resource reference, skip it (appdb will be used)
		if s3StoreConfig.MongoDBResourceRef != nil {
			r.resourceWatcher.AddWatchedResourceIfNotAdded(
				s3StoreConfig.MongoDBResourceRef.Name,
				opsManager.Namespace,
				watch.MongoDB,
				kube.ObjectKeyFromApiObject(opsManager),
			)
		}
	}

	r.watchMongoDBResourcesReferencedByKmip(ctx, opsManager, log)
	r.watchCaReferencedByKmip(opsManager)
}

func setConfigProperty(opsManager *omv1.MongoDBOpsManager, key, value string, log *zap.SugaredLogger) {
	if opsManager.AddConfigIfDoesntExist(key, value) {
		if key == util.MmsMongoUri {
			log.Debugw("Configured property", key, util.RedactMongoURI(value))
		} else {
			log.Debugw("Configured property", key, value)
		}
	}
}

func (r *OpsManagerReconciler) ensureGenKeyInOperatorCluster(ctx context.Context, om *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (map[string][]byte, error) {
	objectKey := kube.ObjectKey(om.Namespace, om.Name+"-gen-key")
	opsManagerSecretPath := r.VaultClient.OpsManagerSecretPathOrEmpty()
	genKeySecretMap, err := r.ReadBinarySecret(ctx, objectKey, opsManagerSecretPath)
	if err == nil {
		return genKeySecretMap, nil
	}

	if secret.SecretNotExist(err) {
		// todo if the key is not found but the AppDB is initialized - OM will fail to start as preflight
		// check will complain that keys are different - we need to validate against this here

		// the length must be equal to 'EncryptionUtils.DES3_KEY_LENGTH' (24) from mms
		token := make([]byte, 24)
		_, err := rand.Read(token)
		if err != nil {
			return nil, err
		}
		keyMap := map[string][]byte{"gen.key": token}

		log.Infof("Creating secret %s", objectKey)

		genKeySecret := secret.Builder().
			SetName(objectKey.Name).
			SetNamespace(objectKey.Namespace).
			SetLabels(map[string]string{}).
			SetByteData(keyMap).
			Build()

		return keyMap, r.PutBinarySecret(ctx, genKeySecret, opsManagerSecretPath)
	}

	return nil, xerrors.Errorf("error reading secret %v: %w", objectKey, err)
}

func (r *OpsManagerReconciler) replicateGenKeyInMemberClusters(ctx context.Context, reconcileHelper *OpsManagerReconcilerHelper, secretMap map[string][]byte) error {
	if !reconcileHelper.opsManager.Spec.IsMultiCluster() {
		return nil
	}
	objectKey := kube.ObjectKey(reconcileHelper.opsManager.Namespace, reconcileHelper.opsManager.Name+"-gen-key")
	opsManagerSecretPath := r.VaultClient.OpsManagerSecretPathOrEmpty()

	genKeySecret := secret.Builder().
		SetName(objectKey.Name).
		SetNamespace(objectKey.Namespace).
		SetLabels(map[string]string{}).
		SetByteData(secretMap).
		Build()

	for _, memberCluster := range reconcileHelper.getHealthyMemberClusters() {
		if err := memberCluster.SecretClient.PutBinarySecret(ctx, genKeySecret, opsManagerSecretPath); err != nil {
			return xerrors.Errorf("error replicating %v secret to cluster %s: %w", objectKey, memberCluster.Name, err)
		}
	}

	return nil
}

func (r *OpsManagerReconciler) replicateQueryableBackupTLSSecretInMemberClusters(ctx context.Context, reconcileHelper *OpsManagerReconcilerHelper) error {
	if !reconcileHelper.opsManager.Spec.IsMultiCluster() {
		return nil
	}

	if !reconcileHelper.opsManager.IsQueryableBackupTLSConfigured() {
		return nil
	}
	labels := map[string]string{}
	if reconcileHelper.opsManager.IsBackupManagedCertificateEnabled() {
		labels = certs.ManagedCertificateOwnerLabels(reconcileHelper.opsManager)
	}
	return r.replicateSecretInMemberClusters(ctx, reconcileHelper, reconcileHelper.opsManager.Namespace, reconcileHelper.opsManager.QueryableBackupTLSSecretName(), labels)
}

func (r *OpsManagerReconciler) replicateSecretInMemberClusters(ctx context.Context, reconcileHelper *OpsManagerReconcilerHelper, namespace string, secretName string, labels map[string]string) error {
	objectKey := kube.ObjectKey(namespace, secretName)
	opsManagerSecretPath := r.VaultClient.OpsManagerSecretPathOrEmpty()
	var source corev1.Secret
	var err error
	if vault.IsVaultSecretBackend() {
		source.Data, err = r.ReadBinarySecret(ctx, objectKey, opsManagerSecretPath)
	} else {
		source, err = r.client.GetSecret(ctx, objectKey)
	}
	if err != nil {
		return xerrors.Errorf("failed to read secret %s: %w", secretName, err)
	}

	newSecret := secret.Builder().
		SetName(objectKey.Name).
		SetNamespace(objectKey.Namespace).
		SetLabels(labels).
		SetByteData(source.Data).
		Build()

	for _, memberCluster := range reconcileHelper.getHealthyMemberClusters() {
		// Never write a member copy back onto the source, including during certificate renewal.
		if source.UID != "" {
			if existing, err := memberCluster.Client.GetSecret(ctx, objectKey); err == nil && existing.UID == source.UID {
				continue
			}
		}
		if err := memberCluster.SecretClient.PutSecretIfChanged(ctx, newSecret, opsManagerSecretPath); err != nil {
			return xerrors.Errorf("error replicating secret %v to cluster %s: %w", objectKey, memberCluster.Name, err)
		}
	}

	return nil
}

func (r *OpsManagerReconciler) replicateTLSCAInMemberClusters(ctx context.Context, reconcileHelper *OpsManagerReconcilerHelper) error {
	if !reconcileHelper.opsManager.Spec.IsMultiCluster() || reconcileHelper.opsManager.GetOpsManagerCA() == "" {
		return nil
	}

	labels := reconcileHelper.opsManager.GetOwnerLabels()
	if reconcileHelper.opsManager.IsManagedCertificateEnabled() {
		labels = certs.ManagedCertificateOwnerLabels(reconcileHelper.opsManager)
	}
	return r.replicateConfigMapInMemberClusters(ctx, reconcileHelper, reconcileHelper.opsManager.Namespace, reconcileHelper.opsManager.GetOpsManagerCA(), labels)
}

func (r *OpsManagerReconciler) replicateLogBackInMemberClusters(ctx context.Context, reconcileHelper *OpsManagerReconcilerHelper) error {
	if !reconcileHelper.opsManager.Spec.IsMultiCluster() || reconcileHelper.opsManager.Spec.Logging == nil {
		return nil
	}

	if reconcileHelper.opsManager.Spec.Logging.LogBackRef != nil {
		if err := r.replicateConfigMapInMemberClusters(ctx, reconcileHelper, reconcileHelper.opsManager.Namespace, reconcileHelper.opsManager.Spec.Logging.LogBackRef.Name, reconcileHelper.opsManager.GetOwnerLabels()); err != nil {
			return err
		}
	}
	if reconcileHelper.opsManager.Spec.Logging.LogBackAccessRef != nil {
		if err := r.replicateConfigMapInMemberClusters(ctx, reconcileHelper, reconcileHelper.opsManager.Namespace, reconcileHelper.opsManager.Spec.Logging.LogBackAccessRef.Name, reconcileHelper.opsManager.GetOwnerLabels()); err != nil {
			return err
		}
	}

	if !reconcileHelper.opsManager.Spec.Backup.Enabled {
		return nil
	}

	if reconcileHelper.opsManager.Spec.Backup.Logging.LogBackRef != nil {
		if err := r.replicateConfigMapInMemberClusters(ctx, reconcileHelper, reconcileHelper.opsManager.Namespace, reconcileHelper.opsManager.Spec.Backup.Logging.LogBackRef.Name, reconcileHelper.opsManager.GetOwnerLabels()); err != nil {
			return err
		}
	}
	if reconcileHelper.opsManager.Spec.Backup.Logging.LogBackAccessRef != nil {
		if err := r.replicateConfigMapInMemberClusters(ctx, reconcileHelper, reconcileHelper.opsManager.Namespace, reconcileHelper.opsManager.Spec.Backup.Logging.LogBackAccessRef.Name, reconcileHelper.opsManager.GetOwnerLabels()); err != nil {
			return err
		}
	}
	return nil
}

func (r *OpsManagerReconciler) replicateAppDBTLSCAInMemberClusters(ctx context.Context, reconcileHelper *OpsManagerReconcilerHelper, appDBConfig *AppDBConfig) error {
	if !reconcileHelper.opsManager.Spec.IsMultiCluster() || appDBConfig.CAConfigMapName == "" {
		return nil
	}

	// With operator-managed certificates the AppDB reconciler publishes the bundle and replicates it
	// to the member clusters. Copying it here too would give every member object two writers that can
	// race on a rotation.
	if opsManager := reconcileHelper.opsManager; opsManager.Spec.AppDB != nil && opsManager.Spec.AppDB.GetSecurity().IsManagedCertificateEnabled() {
		return nil
	}

	return r.replicateConfigMapInMemberClusters(ctx, reconcileHelper, reconcileHelper.opsManager.Namespace, appDBConfig.CAConfigMapName, reconcileHelper.opsManager.GetOwnerLabels())
}

func (r *OpsManagerReconciler) replicateKMIPCAInMemberClusters(ctx context.Context, reconcileHelper *OpsManagerReconcilerHelper) error {
	if !reconcileHelper.opsManager.Spec.IsKmipEnabled() {
		return nil
	}

	return r.replicateConfigMapInMemberClusters(ctx, reconcileHelper, reconcileHelper.opsManager.Namespace, reconcileHelper.opsManager.Spec.Backup.Encryption.Kmip.Server.CA, reconcileHelper.opsManager.GetOwnerLabels())
}

func (r *OpsManagerReconciler) replicateConfigMapInMemberClusters(ctx context.Context, reconcileHelper *OpsManagerReconcilerHelper, namespace string, configMapName string, labels map[string]string) error {
	if !reconcileHelper.opsManager.Spec.IsMultiCluster() || configMapName == "" {
		return nil
	}

	configMapNSName := types.NamespacedName{Name: configMapName, Namespace: namespace}
	source, err := r.client.GetConfigMap(ctx, configMapNSName)
	if err != nil {
		return xerrors.Errorf("failed to read config map %+v from central cluster: %w", configMapNSName, err)
	}

	caConfigMap := configmap.Builder().
		SetLabels(labels).
		SetName(configMapNSName.Name).
		SetNamespace(configMapNSName.Namespace).
		SetData(source.Data).
		Build()

	for _, memberCluster := range reconcileHelper.getHealthyMemberClusters() {
		existing, err := memberCluster.Client.GetConfigMap(ctx, configMapNSName)
		if err != nil && !apiErrors.IsNotFound(err) {
			return xerrors.Errorf("failed to read config map %+v in cluster %s: %w", configMapNSName, memberCluster.Name, err)
		}
		if err == nil {
			// The central cluster can also be a member, so this copy may be the source itself. Don't overwrite
			// it: an external AppDB's managed CA bundle is owned by the database, and the write would drop its
			// owner reference or revert a CA rotation.
			if source.UID != "" && existing.UID == source.UID {
				continue
			}
			// An external multi-cluster AppDB publishes its managed CA bundle into the member clusters too.
			// That copy belongs to the database, which keeps it current and removes it on deletion; writing
			// it here would replace its labels and make the two controllers fight over the same object.
			// A copy this controller already owns keeps its UID label, and a rotation has to refresh it.
			if existing.Labels[util.ManagedCertificateOwnerUIDLabel] != "" && existing.Labels[util.ManagedCertificateOwnerUIDLabel] != labels[util.ManagedCertificateOwnerUIDLabel] {
				continue
			}
		}
		if err := configmap.CreateOrUpdate(ctx, memberCluster.Client, caConfigMap); err != nil && !apiErrors.IsAlreadyExists(err) {
			return xerrors.Errorf("failed to create or update config map %+v in cluster %s: %w", configMapNSName, memberCluster.Name, err)
		}
	}

	return nil
}

func (r *OpsManagerReconciler) getOpsManagerAPIKeySecretName(ctx context.Context, opsManager *omv1.MongoDBOpsManager) (string, workflow.Status) {
	APISecretName, err := opsManager.APIKeySecretName(ctx, r.SecretClient, r.VaultClient.OperatorSecretPathOrEmpty())
	if err != nil {
		return "", workflow.Failed(xerrors.Errorf("failed to get ops-manager API key secret name: %w", err)).WithRetry(10)
	}
	return APISecretName, workflow.OK()
}

func detailedAPIErrorMsg(adminKeySecretName types.NamespacedName) string {
	return fmt.Sprintf("This is a fatal error, as the"+
		" Operator requires public API key for the admin user to exist. Please create the GLOBAL_ADMIN user in "+
		"Ops Manager manually and create a secret '%s' with fields '%s' and '%s'", adminKeySecretName, util.OmPublicApiKey,
		util.OmPrivateKey)
}

// opsManagerCA returns the CA used to reach Ops Manager, when a custom one is configured.
func (r *OpsManagerReconciler) opsManagerCA(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (*string, error) {
	if !opsManager.IsTLSEnabled() {
		return nil, nil
	}
	opsManagerCA := opsManager.GetOpsManagerCA()
	if opsManagerCA == "" {
		log.Info("Custom CA was not provided, will use host root CA")
		return nil, nil
	}
	cm, err := r.client.GetConfigMap(ctx, kube.ObjectKey(opsManager.Namespace, opsManagerCA))
	if err != nil {
		return nil, err
	}
	ca := cm.Data["mms-ca.crt"]
	return &ca, nil
}

// prepareOpsManager ensures the admin user is created and the admin public key exists. It returns the instance of
// api.OpsManagerAdmin to perform future Ops Manager configuration
// Note the exception handling logic - if the controller fails to save the public API key secret - it cannot fix this
// manually (the first OM user can be created only once) - so the resource goes to Failed state and shows the message
// asking the user to fix this manually.
// Theoretically, the Operator could remove the appdb StatefulSet (as the OM must be empty without any user data) and
// allow the db to get recreated, but this is a quite radical operation.
func (r *OpsManagerReconciler) prepareOpsManager(ctx context.Context, opsManager *omv1.MongoDBOpsManager, centralURL string, log *zap.SugaredLogger) (workflow.Status, api.OpsManagerAdmin) {
	// We won't support cross-namespace secrets until CLOUDP-46636 is resolved
	adminObjectKey := kube.ObjectKey(opsManager.Namespace, opsManager.Spec.AdminSecret)
	operatorVaultPath := r.VaultClient.OperatorSecretPathOrEmpty()

	// 1. Read the admin secret
	userData, err := r.ReadSecret(ctx, adminObjectKey, operatorVaultPath)

	if secret.SecretNotExist(err) {
		// This requires user actions - let's wait a bit longer than 10 seconds
		return workflow.Failed(xerrors.Errorf("the secret %s doesn't exist - you need to create it to finish Ops Manager initialization", adminObjectKey)).WithRetry(60), nil
	} else if err != nil {
		return workflow.Failed(err), nil
	}

	newUser, err := newUserFromSecret(userData)
	if err != nil {
		return workflow.Failed(xerrors.Errorf("failed to read user data from the secret %s: %w", adminObjectKey, err)), nil
	}

	var ca *string
	if opsManager.IsTLSEnabled() {
		log.Debug("TLS is enabled, creating the first user with the mms-ca.crt")
		ca, err = r.opsManagerCA(ctx, opsManager, log)
		if err != nil {
			return workflow.Failed(xerrors.Errorf("failed to retrieve om ca certificate to create the initial user: %w", err)).WithRetry(30), nil
		}
	}

	APISecretName, status := r.getOpsManagerAPIKeySecretName(ctx, opsManager)
	if !status.IsOK() {
		return status, nil
	}
	adminKeySecretName := kube.ObjectKey(operatorNamespace(), APISecretName)
	// 2. Create a user in Ops Manager if necessary. Note, that we don't send the request if the API key secret exists.
	// This is because of the weird Ops Manager /unauth endpoint logic: it allows to create any number of users though only
	// the first one will have GLOBAL_ADMIN permission. So we should avoid the situation when the admin changes the
	// user secret and reconciles OM resource and the new user (non admin one) is created overriding the previous API secret
	_, err = r.ReadSecret(ctx, adminKeySecretName, operatorVaultPath)
	if secret.SecretNotExist(err) {
		apiKey, err := r.omInitializer.TryCreateUser(ctx, centralURL, opsManager.Spec.Version, newUser, ca)
		if err != nil {
			// Will wait more than usual (10 seconds) as most of all the problem needs to get fixed by the user
			// by modifying the credentials secret
			return workflow.Failed(xerrors.Errorf("failed to create an admin user in Ops Manager: %w", err)).WithRetry(30), nil
		}

		// Recreate an admin key secret in the Operator namespace if the user was created
		if apiKey.PublicKey != "" {
			log.Infof("Created an admin user %s with GLOBAL_ADMIN role", newUser.Username)

			// The structure matches the structure of a credentials secret used by normal mongodb resources
			secretData := map[string]string{util.OmPublicApiKey: apiKey.PublicKey, util.OmPrivateKey: apiKey.PrivateKey}

			if err = r.client.DeleteSecret(ctx, adminKeySecretName); err != nil && !secret.SecretNotExist(err) {
				// TODO our desired behavior is not to fail but just append the warning to the status (CLOUDP-51340)
				return workflow.Failed(xerrors.Errorf("failed to replace a secret for admin public api key. %s. The error : %w",
					detailedAPIErrorMsg(adminKeySecretName), err)).WithRetry(300), nil
			}

			adminSecret := secret.Builder().
				SetNamespace(adminKeySecretName.Namespace).
				SetName(adminKeySecretName.Name).
				SetStringMapToData(secretData).
				SetLabels(map[string]string{}).Build()

			if err := r.PutSecret(ctx, adminSecret, operatorVaultPath); err != nil {
				return workflow.Failed(xerrors.Errorf("failed to create a secret for admin public api key. %s. The error : %w",
					detailedAPIErrorMsg(adminKeySecretName), err)).WithRetry(30), nil
			}
			log.Infof("Created a secret for admin public api key %s", adminKeySecretName)
		} else {
			log.Debug("Ops Manager did not return a valid User object.")
		}
	}

	// 3. Final validation of admin secret. We must ensure it's refreshed by the informers as ReadCredentials
	// is going to fail otherwise.
	readAdminKeySecretFunc := func() (string, bool) {
		if _, err = r.ReadSecret(ctx, adminKeySecretName, operatorVaultPath); err != nil {
			return fmt.Sprintf("%v", err), false
		}
		return "", true
	}
	if found, msg := util.DoAndRetry(ctx, readAdminKeySecretFunc, log, 10, 5); !found {
		return workflow.Failed(xerrors.Errorf("admin API key secret for Ops Manager doesn't exist - was it removed accidentally? %s. The error: %s",
			detailedAPIErrorMsg(adminKeySecretName), msg)).WithRetry(30), nil
	}

	admin, err := r.opsManagerAdmin(ctx, opsManager, centralURL, ca, log)
	if err != nil {
		return workflow.Failed(err), nil
	}
	return workflow.OK(), admin
}

// opsManagerAdmin builds the admin client from the api key Secret the operator created.
func (r *OpsManagerReconciler) opsManagerAdmin(ctx context.Context, opsManager *omv1.MongoDBOpsManager, centralURL string, ca *string, log *zap.SugaredLogger) (api.OpsManagerAdmin, error) {
	operatorVaultPath := r.VaultClient.OperatorSecretPathOrEmpty()
	// Ops Manager api key Secret has the same structure as the MongoDB credentials secret
	APIKeySecretName, err := opsManager.APIKeySecretName(ctx, r.SecretClient, operatorVaultPath)
	if err != nil {
		return nil, err
	}

	cred, err := project.ReadCredentials(ctx, r.SecretClient, kube.ObjectKey(operatorNamespace(), APIKeySecretName), log)
	if err != nil {
		return nil, xerrors.Errorf("failed to locate the api key secret. The error : %w", err)
	}
	return r.omAdminProvider(centralURL, cred.PublicAPIKey, cred.PrivateAPIKey, ca), nil
}

// prepareBackupInOpsManager makes the changes to backup admin configuration based on the Ops Manager spec
func (r *OpsManagerReconciler) prepareBackupInOpsManager(ctx context.Context, reconcileHelper *OpsManagerReconcilerHelper, opsManager *omv1.MongoDBOpsManager, omAdmin api.OpsManagerAdmin, appDBConfig *AppDBConfig, log *zap.SugaredLogger) workflow.Status {
	if !opsManager.Spec.Backup.Enabled {
		return workflow.OK()
	}

	// 1. Enabling Daemon Config if necessary
	backupFQDNs := reconcileHelper.BackupDaemonHeadlessFQDNs()
	for _, fqdn := range backupFQDNs {
		dc, err := omAdmin.ReadDaemonConfig(ctx, fqdn.hostname, util.PvcMountPathHeadDb)
		if apierror.NewNonNil(err).ErrorBackupDaemonConfigIsNotFound() {
			log.Infow("Backup Daemon is not configured, enabling it", "hostname", fqdn.hostname, "headDB", util.PvcMountPathHeadDb)

			err = omAdmin.CreateDaemonConfig(ctx, fqdn.hostname, util.PvcMountPathHeadDb, opsManager.GetMemberClusterBackupAssignmentLabels(fqdn.memberClusterName))
			if apierror.NewNonNil(err).ErrorBackupDaemonConfigIsNotFound() {
				// Unfortunately by this time backup daemon may not have been started yet, and we don't have proper
				// mechanism to ensure this using readiness probe, so we just retry
				return workflow.Pending("BackupDaemon hasn't started yet")
			} else if err != nil {
				return workflow.Failed(xerrors.New(err.Error()))
			}
		} else if err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		} else {
			// The Assignment Labels are the only thing that can change at the moment.
			// If we add new features for controlling the Backup Daemons, we may want
			// to compare the whole backup.DaemonConfig objects.
			assignmentLabels := opsManager.GetMemberClusterBackupAssignmentLabels(fqdn.memberClusterName)
			if !reflect.DeepEqual(assignmentLabels, dc.Labels) {
				dc.Labels = assignmentLabels
				err = omAdmin.UpdateDaemonConfig(ctx, dc)
				if err != nil {
					return workflow.Failed(xerrors.New(err.Error()))
				}
			}
		}
	}

	// 2. Oplog store configs
	status := r.ensureOplogStoresInOpsManager(ctx, opsManager, omAdmin, log)

	// 3. S3 Oplog Configs
	status = status.Merge(r.ensureS3OplogStoresInOpsManager(ctx, opsManager, omAdmin, appDBConfig, log))

	// 4. S3 Configs
	status = status.Merge(r.ensureS3ConfigurationInOpsManager(ctx, opsManager, omAdmin, appDBConfig, log))

	// 5. Block store configs
	status = status.Merge(r.ensureBlockStoresInOpsManager(ctx, opsManager, omAdmin, log))

	// 6. FileSystem store configs
	status = status.Merge(r.ensureFileSystemStoreConfigurationInOpsManager(ctx, opsManager, omAdmin))
	if len(opsManager.Spec.Backup.S3Configs) == 0 && len(opsManager.Spec.Backup.BlockStoreConfigs) == 0 && len(opsManager.Spec.Backup.FileSystemStoreConfigs) == 0 {
		return status.Merge(workflow.Invalid("Either S3 or Blockstore or FileSystem Snapshot configuration is required for backup").WithTargetPhase(mdbstatus.PhasePending))
	}

	return status
}

// ensureOplogStoresInOpsManager aligns the oplog stores in Ops Manager with the Operator state. So it adds the new configs
// and removes the non-existing ones. Note that there's no update operation as so far the Operator manages only one field
// 'path'. This will allow users to make any additional changes to the file system stores using Ops Manager UI and the
// Operator won't override them
func (r *OpsManagerReconciler) ensureOplogStoresInOpsManager(ctx context.Context, opsManager *omv1.MongoDBOpsManager, omAdmin api.OplogStoreAdmin, log *zap.SugaredLogger) workflow.Status {
	if !opsManager.Spec.Backup.Enabled {
		return workflow.OK()
	}

	opsManagerOplogConfigs, err := omAdmin.ReadOplogStoreConfigs(ctx)
	if err != nil {
		return workflow.Failed(xerrors.New(err.Error()))
	}

	// Creating new configs
	operatorOplogConfigs := opsManager.Spec.Backup.OplogStoreConfigs
	configsToCreate := identifiable.SetDifferenceGeneric(operatorOplogConfigs, opsManagerOplogConfigs)
	for _, v := range configsToCreate {
		omConfig, status := r.buildOMDatastoreConfig(ctx, opsManager, v.(omv1.DataStoreConfig))
		if !status.IsOK() {
			return status
		}
		log.Debugw("Creating Oplog Store in Ops Manager", "id", omConfig.Id, "ssl", omConfig.UseSSL)
		if err = omAdmin.CreateOplogStoreConfig(ctx, omConfig); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	// Updating existing configs. It intersects the OM API configs with Operator spec configs and returns pairs
	//["omConfig", "operatorConfig"].
	configsToUpdate := identifiable.SetIntersectionGeneric(opsManagerOplogConfigs, operatorOplogConfigs)
	for _, v := range configsToUpdate {
		omConfig := v[0].(backup.DataStoreConfig)
		operatorConfig := v[1].(omv1.DataStoreConfig)
		operatorView, status := r.buildOMDatastoreConfig(ctx, opsManager, operatorConfig)
		if !status.IsOK() {
			return status
		}

		// Now we need to merge the Operator version into the OM one overriding only the fields that the Operator
		// "owns"
		configToUpdate := operatorView.MergeIntoOpsManagerConfig(omConfig)
		log.Debugw("Updating Oplog Store in Ops Manager", "id", configToUpdate.Id, "ssl", configToUpdate.UseSSL)
		if err = omAdmin.UpdateOplogStoreConfig(ctx, configToUpdate); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	// Removing non-existing configs
	configsToRemove := identifiable.SetDifferenceGeneric(opsManagerOplogConfigs, opsManager.Spec.Backup.OplogStoreConfigs)
	for _, v := range configsToRemove {
		log.Debugf("Removing Oplog Store %s from Ops Manager", v.Identifier())
		if err = omAdmin.DeleteOplogStoreConfig(ctx, v.Identifier().(string)); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	operatorS3OplogConfigs := opsManager.Spec.Backup.S3OplogStoreConfigs
	if len(operatorOplogConfigs) == 0 && len(operatorS3OplogConfigs) == 0 {
		return workflow.Invalid("Oplog Store configuration is required for backup").WithTargetPhase(mdbstatus.PhasePending)
	}
	return workflow.OK()
}

func (r *OpsManagerReconciler) ensureS3OplogStoresInOpsManager(ctx context.Context, opsManager *omv1.MongoDBOpsManager, s3OplogAdmin api.S3OplogStoreAdmin, appDBConfig *AppDBConfig, log *zap.SugaredLogger) workflow.Status {
	if !opsManager.Spec.Backup.Enabled {
		return workflow.OK()
	}

	opsManagerS3OpLogConfigs, err := s3OplogAdmin.ReadS3OplogStoreConfigs(ctx)
	if err != nil {
		return workflow.Failed(xerrors.New(err.Error()))
	}

	// Creating new configs
	s3OperatorOplogConfigs := opsManager.Spec.Backup.S3OplogStoreConfigs
	configsToCreate := identifiable.SetDifferenceGeneric(s3OperatorOplogConfigs, opsManagerS3OpLogConfigs)
	for _, v := range configsToCreate {
		omConfig, status := r.buildOMS3Config(ctx, opsManager, v.(omv1.S3Config), true, appDBConfig)
		if !status.IsOK() {
			return status
		}
		log.Infow("Creating S3 Oplog Store in Ops Manager", "id", omConfig.Id)
		if err = s3OplogAdmin.CreateS3OplogStoreConfig(ctx, omConfig); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	// Updating existing configs. It intersects the OM API configs with Operator spec configs and returns pairs
	//["omConfig", "operatorConfig"].
	configsToUpdate := identifiable.SetIntersectionGeneric(opsManagerS3OpLogConfigs, s3OperatorOplogConfigs)
	for _, v := range configsToUpdate {
		omConfig := v[0].(backup.S3Config)
		operatorConfig := v[1].(omv1.S3Config)
		operatorView, status := r.buildOMS3Config(ctx, opsManager, operatorConfig, true, appDBConfig)
		if !status.IsOK() {
			return status
		}
		if err := validatePortableBackupUpdate(omConfig, operatorView); err != nil {
			return workflow.Failed(err)
		}

		// Now we need to merge the Operator version into the OM one overriding only the fields that the Operator
		// "owns"
		configToUpdate := operatorView.MergeIntoOpsManagerConfig(omConfig)
		log.Infow("Updating S3 Oplog Store in Ops Manager", "id", configToUpdate.Id)
		if err = s3OplogAdmin.UpdateS3OplogConfig(ctx, configToUpdate); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	// Removing non-existing configs
	configsToRemove := identifiable.SetDifferenceGeneric(opsManagerS3OpLogConfigs, opsManager.Spec.Backup.S3OplogStoreConfigs)
	for _, v := range configsToRemove {
		log.Infof("Removing Oplog Store %s from Ops Manager", v.Identifier())
		if err = s3OplogAdmin.DeleteS3OplogStoreConfig(ctx, v.Identifier().(string)); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	operatorOplogConfigs := opsManager.Spec.Backup.OplogStoreConfigs
	if len(operatorOplogConfigs) == 0 && len(s3OperatorOplogConfigs) == 0 {
		return workflow.Invalid("Oplog Store configuration is required for backup").WithTargetPhase(mdbstatus.PhasePending)
	}
	return workflow.OK()
}

// ensureBlockStoresInOpsManager aligns the blockStore configs in Ops Manager with the Operator state. So it adds the new configs
// and removes the non-existing ones. Note that there's no update operation as so far the Operator manages only one field
// 'path'. This will allow users to make any additional changes to the file system stores using Ops Manager UI and the
// Operator won't override them
func (r *OpsManagerReconciler) ensureBlockStoresInOpsManager(ctx context.Context, opsManager *omv1.MongoDBOpsManager, omAdmin api.BlockStoreAdmin, log *zap.SugaredLogger) workflow.Status {
	if !opsManager.Spec.Backup.Enabled {
		return workflow.OK()
	}

	opsManagerBlockStoreConfigs, err := omAdmin.ReadBlockStoreConfigs(ctx)
	if err != nil {
		return workflow.Failed(xerrors.New(err.Error()))
	}

	// Creating new configs
	operatorBlockStoreConfigs := opsManager.Spec.Backup.BlockStoreConfigs
	configsToCreate := identifiable.SetDifferenceGeneric(operatorBlockStoreConfigs, opsManagerBlockStoreConfigs)
	for _, v := range configsToCreate {
		omConfig, status := r.buildOMDatastoreConfig(ctx, opsManager, v.(omv1.DataStoreConfig))
		if !status.IsOK() {
			return status
		}
		log.Debugw("Creating Block Store in Ops Manager", "id", omConfig.Id, "ssl", omConfig.UseSSL)
		if err = omAdmin.CreateBlockStoreConfig(ctx, omConfig); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	// Updating existing configs. It intersects the OM API configs with Operator spec configs and returns pairs
	//["omConfig", "operatorConfig"].
	configsToUpdate := identifiable.SetIntersectionGeneric(opsManagerBlockStoreConfigs, operatorBlockStoreConfigs)
	for _, v := range configsToUpdate {
		omConfig := v[0].(backup.DataStoreConfig)
		operatorConfig := v[1].(omv1.DataStoreConfig)
		operatorView, status := r.buildOMDatastoreConfig(ctx, opsManager, operatorConfig)
		if !status.IsOK() {
			return status
		}

		// Now we need to merge the Operator version into the OM one overriding only the fields that the Operator
		// "owns"
		configToUpdate := operatorView.MergeIntoOpsManagerConfig(omConfig)
		log.Debugw("Updating Block Store in Ops Manager", "id", configToUpdate.Id, "ssl", configToUpdate.UseSSL)
		if err = omAdmin.UpdateBlockStoreConfig(ctx, configToUpdate); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	// Removing non-existing configs
	configsToRemove := identifiable.SetDifferenceGeneric(opsManagerBlockStoreConfigs, opsManager.Spec.Backup.BlockStoreConfigs)
	for _, v := range configsToRemove {
		log.Debugf("Removing Block Store %s from Ops Manager", v.Identifier())
		if err = omAdmin.DeleteBlockStoreConfig(ctx, v.Identifier().(string)); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}
	return workflow.OK()
}

func (r *OpsManagerReconciler) ensureS3ConfigurationInOpsManager(ctx context.Context, opsManager *omv1.MongoDBOpsManager, omAdmin api.S3StoreBlockStoreAdmin, appDBConfig *AppDBConfig, log *zap.SugaredLogger) workflow.Status {
	if !opsManager.Spec.Backup.Enabled {
		return workflow.OK()
	}

	opsManagerS3Configs, err := omAdmin.ReadS3Configs(ctx)
	if err != nil {
		return workflow.Failed(xerrors.New(err.Error()))
	}

	operatorS3Configs := opsManager.Spec.Backup.S3Configs
	configsToCreate := identifiable.SetDifferenceGeneric(operatorS3Configs, opsManagerS3Configs)
	for _, config := range configsToCreate {
		omConfig, status := r.buildOMS3Config(ctx, opsManager, config.(omv1.S3Config), false, appDBConfig)
		if !status.IsOK() {
			return status
		}

		log.Infow("Creating S3Config in Ops Manager", "id", omConfig.Id)
		if err := omAdmin.CreateS3Config(ctx, omConfig); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	// Updating existing configs. It intersects the OM API configs with Operator spec configs and returns pairs
	//["omConfig", "operatorConfig"].
	configsToUpdate := identifiable.SetIntersectionGeneric(opsManagerS3Configs, operatorS3Configs)
	for _, v := range configsToUpdate {
		omConfig := v[0].(backup.S3Config)
		operatorConfig := v[1].(omv1.S3Config)
		operatorView, status := r.buildOMS3Config(ctx, opsManager, operatorConfig, false, appDBConfig)
		if !status.IsOK() {
			return status
		}
		if err := validatePortableBackupUpdate(omConfig, operatorView); err != nil {
			return workflow.Failed(err)
		}

		// Now we need to merge the Operator version into the OM one overriding only the fields that the Operator
		// "owns"
		configToUpdate := operatorView.MergeIntoOpsManagerConfig(omConfig)
		log.Infow("Updating S3Config in Ops Manager", "id", configToUpdate.Id)
		if err = omAdmin.UpdateS3Config(ctx, configToUpdate); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	configsToRemove := identifiable.SetDifferenceGeneric(opsManagerS3Configs, operatorS3Configs)
	for _, config := range configsToRemove {
		log.Infof("Removing S3Config %s from Ops Manager", config.Identifier())
		if err := omAdmin.DeleteS3Config(ctx, config.Identifier().(string)); err != nil {
			return workflow.Failed(xerrors.New(err.Error()))
		}
	}

	return workflow.OK()
}

// readS3Credentials reads the access and secret keys from the awsCredentials secret specified
// in the resource
func (r *OpsManagerReconciler) readS3Credentials(ctx context.Context, s3SecretName, namespace string) (*backup.S3Credentials, error) {
	s3SecretData, err := r.ReadSecret(ctx, kube.ObjectKey(namespace, s3SecretName), r.VaultClient.OperatorSecretPathOrEmpty())
	if err != nil {
		return nil, xerrors.New(err.Error())
	}

	s3Creds := &backup.S3Credentials{}
	if accessKey, ok := s3SecretData[util.S3AccessKey]; !ok {
		return nil, xerrors.Errorf("key %s was not present in the secret %s", util.S3AccessKey, s3SecretName)
	} else {
		s3Creds.AccessKey = accessKey
	}

	if secretKey, ok := s3SecretData[util.S3SecretKey]; !ok {
		return nil, xerrors.Errorf("key %s was not present in the secret %s", util.S3SecretKey, s3SecretName)
	} else {
		s3Creds.SecretKey = secretKey
	}

	return s3Creds, nil
}

// ensureFileSystemStoreConfigurationInOpsManage makes sure that the FileSystem snapshot stores specified in the
// MongoDB CR are configured correctly in OpsManager.
func (r *OpsManagerReconciler) ensureFileSystemStoreConfigurationInOpsManager(ctx context.Context, opsManager *omv1.MongoDBOpsManager, omAdmin api.OpsManagerAdmin) workflow.Status {
	opsManagerFSStoreConfigs, err := omAdmin.ReadFileSystemStoreConfigs(ctx)
	if err != nil {
		return workflow.Failed(xerrors.New(err.Error()))
	}

	fsStoreNames := make(map[string]struct{})
	for _, e := range opsManager.Spec.Backup.FileSystemStoreConfigs {
		fsStoreNames[e.Name] = struct{}{}
	}
	// count the number of FS snapshots configured in OM and match them with the one in CR.
	countFS := 0

	for _, e := range opsManagerFSStoreConfigs {
		if _, ok := fsStoreNames[e.Id]; ok {
			countFS++
		}
	}

	if countFS != len(opsManager.Spec.Backup.FileSystemStoreConfigs) {
		return workflow.Failed(xerrors.Errorf("Not all fileSystem snapshots have been configured in OM."))
	}
	return workflow.OK()
}

// shouldUseAppDb accepts an S3Config and returns true if the AppDB should be used
// for this S3 configuration. Otherwise, a MongoDB resource is configured for use.
func shouldUseAppDb(config omv1.S3Config) bool {
	return config.MongoDBResourceRef == nil
}

// buildAppDbOMS3Config creates a backup.S3Config which is configured to use The AppDb.
func (r *OpsManagerReconciler) buildAppDbOMS3Config(ctx context.Context, om *omv1.MongoDBOpsManager, config omv1.S3Config, isOpLog bool, connectionString string, caConfigMapName string) (backup.S3Config, workflow.Status) {
	var s3Creds *backup.S3Credentials

	if !config.IRSAEnabled {
		var err error
		s3Creds, err = r.readS3Credentials(ctx, config.S3SecretRef.Name, om.Namespace)
		if err != nil {
			return backup.S3Config{}, workflow.Failed(xerrors.New(err.Error()))
		}
	}

	bucket := backup.S3Bucket{
		Endpoint: config.S3BucketEndpoint,
		Name:     config.S3BucketName,
	}

	customCAOpts, err := r.readCustomCAFilePathsAndContents(ctx, om, caConfigMapName, isOpLog)
	if err != nil {
		return backup.S3Config{}, workflow.Failed(xerrors.New(err.Error()))
	}

	return backup.NewS3Config(om, config, connectionString, customCAOpts, bucket, s3Creds), workflow.OK()
}

// buildMongoDbOMS3Config creates a backup.S3Config which is configured to use a referenced
// MongoDB resource.
func (r *OpsManagerReconciler) buildMongoDbOMS3Config(ctx context.Context, opsManager *omv1.MongoDBOpsManager, config omv1.S3Config, isOpLog bool, caConfigMapName string) (backup.S3Config, workflow.Status) {
	mongodb, status := r.getMongoDbForS3Config(ctx, opsManager, config)
	if !status.IsOK() {
		return backup.S3Config{}, status
	}

	if status := validateS3Config(mongodb.GetAuthenticationModes(), mongodb.GetResourceName(), config); !status.IsOK() {
		return backup.S3Config{}, status
	}

	userName, password, connectionStringDatabase, status := r.getS3MongoDbUserNameAndPassword(ctx, mongodb.GetAuthenticationModes(), opsManager.Namespace, config)
	if !status.IsOK() {
		return backup.S3Config{}, status
	}

	var s3Creds *backup.S3Credentials
	var err error

	if !config.IRSAEnabled {
		s3Creds, err = r.readS3Credentials(ctx, config.S3SecretRef.Name, opsManager.Namespace)
		if err != nil {
			return backup.S3Config{}, workflow.Failed(err)
		}
	}

	uri := mongodb.BuildConnectionString(userName, password, connectionStringDatabase, connectionstring.SchemeMongoDB, map[string]string{})

	bucket := backup.S3Bucket{
		Endpoint: config.S3BucketEndpoint,
		Name:     config.S3BucketName,
	}

	customCAOpts, err := r.readCustomCAFilePathsAndContents(ctx, opsManager, caConfigMapName, isOpLog)
	if err != nil {
		return backup.S3Config{}, workflow.Failed(err)
	}

	return backup.NewS3Config(opsManager, config, uri, customCAOpts, bucket, s3Creds), workflow.OK()
}

// readCustomCAFilePathsAndContents returns the filepath and contents of the custom CA which is used to configure
// the S3Store.
func (r *OpsManagerReconciler) readCustomCAFilePathsAndContents(ctx context.Context, opsManager *omv1.MongoDBOpsManager, caConfigMapName string, isOpLog bool) ([]backup.S3CustomCertificate, error) {
	var customCertificates []backup.S3CustomCertificate
	var err error

	if isOpLog {
		customCertificates, err = getCAs(ctx, opsManager.Spec.Backup.S3OplogStoreConfigs, opsManager.Namespace, r.client)
	} else {
		customCertificates, err = getCAs(ctx, opsManager.Spec.Backup.S3Configs, opsManager.Namespace, r.client)
	}

	if err != nil {
		return customCertificates, err
	}

	if caConfigMapName != "" {
		cmContents, err := configmap.ReadKey(ctx, r.client, "ca-pem", kube.ObjectKey(opsManager.Namespace, caConfigMapName))
		if err != nil {
			return []backup.S3CustomCertificate{}, xerrors.New(err.Error())
		}
		customCertificates = append(customCertificates, backup.S3CustomCertificate{
			Filename:   omv1.GetAppDBCaPemPath(),
			CertString: cmContents,
		})
	}

	return customCertificates, nil
}

func getCAs(ctx context.Context, s3Config []omv1.S3Config, ns string, client secret.Getter) ([]backup.S3CustomCertificate, error) {
	var certificates []backup.S3CustomCertificate
	for _, config := range s3Config {
		for _, backupCert := range config.CustomCertificateSecretRefs {
			if backupCert.Name != "" {
				aliasName := backupCert.Name + "/" + backupCert.Key
				if cmContents, err := secret.ReadKey(ctx, client, backupCert.Key, kube.ObjectKey(ns, backupCert.Name)); err != nil {
					return []backup.S3CustomCertificate{}, xerrors.New(err.Error())
				} else {
					certificates = append(certificates, backup.S3CustomCertificate{
						Filename:   aliasName,
						CertString: cmContents,
					})
				}
			}
		}
	}
	return certificates, nil
}

// buildOMS3Config builds the OM API S3 config from the Operator OM CR configuration. This involves some logic to
// get the mongo URI, which points to either the external resource or to the AppDB
func (r *OpsManagerReconciler) buildOMS3Config(ctx context.Context, opsManager *omv1.MongoDBOpsManager, config omv1.S3Config, isOpLog bool, appDBConfig *AppDBConfig) (backup.S3Config, workflow.Status) {
	if shouldUseAppDb(config) {
		return r.buildAppDbOMS3Config(ctx, opsManager, config, isOpLog, appDBConfig.ConnectionString, appDBConfig.CAConfigMapName)
	}
	return r.buildMongoDbOMS3Config(ctx, opsManager, config, isOpLog, appDBConfig.CAConfigMapName)
}

func validatePortableBackupUpdate(current, desired backup.S3Config) error {
	if current.PortableBackupEnabled != nil && *current.PortableBackupEnabled &&
		desired.PortableBackupEnabled != nil && !*desired.PortableBackupEnabled {
		return fmt.Errorf("portableBackupEnabled cannot be set to false for S3 store %q because Ops Manager does not allow portable backups to be disabled once enabled", desired.Id)
	}
	return nil
}

// getMongoDbForS3Config returns the referenced MongoDB resource which should be used when configuring the backup config.
func (r *OpsManagerReconciler) getMongoDbForS3Config(ctx context.Context, opsManager *omv1.MongoDBOpsManager, config omv1.S3Config) (S3ConfigGetter, workflow.Status) {
	mongodb, mongodbMulti := &mdbv1.MongoDB{}, &mdbmulti.MongoDBMultiCluster{}
	mongodbObjectKey := config.MongodbResourceObjectKey(opsManager)

	err := r.client.Get(ctx, mongodbObjectKey, mongodb)
	if err != nil {
		if secret.SecretNotExist(err) {

			// try to fetch mongodbMulti if it exists
			err = r.client.Get(ctx, mongodbObjectKey, mongodbMulti)
			if err != nil {
				if secret.SecretNotExist(err) {
					// Returning pending as the user may create the mongodb resource soon
					return nil, workflow.Pending("The MongoDB object %s doesn't exist", mongodbObjectKey)
				}
				return nil, workflow.Failed(xerrors.New(err.Error()))
			}
			return mongodbMulti, workflow.OK()
		}

		return nil, workflow.Failed(err)
	}

	return mongodb, workflow.OK()
}

// getS3MongoDbUserNameAndPassword returns userName, password, connectionStringDatabase,
// and status if MongoDB resource has scram-sha enabled.
// Note, that we don't worry if the 'mongodbUserRef' is specified but SCRAM-SHA is not enabled - we just ignore the
// user.
func (r *OpsManagerReconciler) getS3MongoDbUserNameAndPassword(ctx context.Context, modes []string, namespace string, config omv1.S3Config) (string, string, string, workflow.Status) {
	if !stringutil.Contains(modes, util.SCRAM) {
		return "", "", "", workflow.OK()
	}
	mongodbUser := &user.MongoDBUser{}
	mongodbUserObjectKey := config.MongodbUserObjectKey(namespace)
	err := r.client.Get(ctx, mongodbUserObjectKey, mongodbUser)
	if secret.SecretNotExist(err) {
		return "", "", "", workflow.Pending("The MongoDBUser object %s doesn't exist", mongodbUserObjectKey)
	}
	if err != nil {
		return "", "", "", workflow.Failed(xerrors.Errorf("Failed to fetch the user %s: %w", mongodbUserObjectKey, err))
	}
	if status := validateBackupStoreUser(mongodbUser, mongodbUserObjectKey); !status.IsOK() {
		return "", "", "", status
	}
	userName := mongodbUser.Spec.Username
	connectionStringDatabase := mongodbUser.Spec.ConnectionStringDatabase
	password, err := mongodbUser.GetPassword(ctx, r.SecretClient)
	if err != nil {
		return "", "", "", workflow.Failed(xerrors.Errorf("Failed to read password for the user %s: %w", mongodbUserObjectKey, err))
	}
	return userName, password, connectionStringDatabase, workflow.OK()
}

// buildOMDatastoreConfig builds the OM API datastore config based on the Kubernetes OM resource one.
// To do this it may need to read the Mongodb User and its password to build mongodb url correctly
func (r *OpsManagerReconciler) buildOMDatastoreConfig(ctx context.Context, opsManager *omv1.MongoDBOpsManager, operatorConfig omv1.DataStoreConfig) (backup.DataStoreConfig, workflow.Status) {
	mongodb := &mdbv1.MongoDB{}
	mongodbObjectKey := operatorConfig.MongodbResourceObjectKey(opsManager.Namespace)

	err := r.client.Get(ctx, mongodbObjectKey, mongodb)
	if err != nil {
		if secret.SecretNotExist(err) {
			// Returning pending as the user may create the mongodb resource soon
			return backup.DataStoreConfig{}, workflow.Pending("The MongoDB object %s doesn't exist", mongodbObjectKey)
		}
		return backup.DataStoreConfig{}, workflow.Failed(xerrors.New(err.Error()))
	}

	status := validateDataStoreConfig(mongodb.Spec.Security.Authentication.GetModes(), mongodb.Name, operatorConfig)
	if !status.IsOK() {
		return backup.DataStoreConfig{}, status
	}

	// If MongoDB resource has scram-sha enabled then we need to read the username and the password.
	// Note, that we don't worry if the 'mongodbUserRef' is specified but SCRAM-SHA is not enabled - we just ignore the
	// user
	var userName, password, connectionStringDatabase string
	if stringutil.Contains(mongodb.Spec.Security.Authentication.GetModes(), util.SCRAM) {
		mongodbUser := &user.MongoDBUser{}
		mongodbUserObjectKey := operatorConfig.MongodbUserObjectKey(opsManager.Namespace)
		err := r.client.Get(ctx, mongodbUserObjectKey, mongodbUser)
		if secret.SecretNotExist(err) {
			return backup.DataStoreConfig{}, workflow.Pending("The MongoDBUser object %s doesn't exist", operatorConfig.MongodbResourceObjectKey(opsManager.Namespace))
		}
		if err != nil {
			return backup.DataStoreConfig{}, workflow.Failed(xerrors.Errorf("Failed to fetch the user %s: %w", operatorConfig.MongodbResourceObjectKey(opsManager.Namespace), err))
		}
		if status := validateBackupStoreUser(mongodbUser, mongodbUserObjectKey); !status.IsOK() {
			return backup.DataStoreConfig{}, status
		}
		userName = mongodbUser.Spec.Username
		connectionStringDatabase = mongodbUser.Spec.ConnectionStringDatabase
		password, err = mongodbUser.GetPassword(ctx, r.SecretClient)
		if err != nil {
			return backup.DataStoreConfig{}, workflow.Failed(xerrors.Errorf("Failed to read password for the user %s: %w", mongodbUserObjectKey, err))
		}
	}

	tls := mongodb.Spec.Security.TLSConfig.Enabled
	mongoUri := mongodb.BuildConnectionString(userName, password, connectionStringDatabase, connectionstring.SchemeMongoDB, map[string]string{})
	return backup.NewDataStoreConfig(operatorConfig.Name, mongoUri, tls, operatorConfig.AssignmentLabels), workflow.OK()
}

func validateS3Config(modes []string, mdbName string, s3Config omv1.S3Config) workflow.Status {
	return validateConfig(modes, mdbName, s3Config.MongoDBUserRef, "S3 metadata database")
}

func validateDataStoreConfig(modes []string, mdbName string, dataStoreConfig omv1.DataStoreConfig) workflow.Status {
	return validateConfig(modes, mdbName, dataStoreConfig.MongoDBUserRef, "Oplog/Blockstore databases")
}

// validateBackupStoreUser rejects a MongoDBUser that Ops Manager cannot use to connect to a backup
// database. Ops Manager connects to them with a username and password (SCRAM), and a user with
// spec.clientCertificate authenticates with an x509 certificate and has no password.
func validateBackupStoreUser(mongodbUser *user.MongoDBUser, key client.ObjectKey) workflow.Status {
	if mongodbUser.Spec.ClientCertificate != nil {
		return workflow.Failed(xerrors.Errorf("MongoDBUser %s uses spec.clientCertificate (x509), but Ops Manager backup databases support only SCRAM users", key))
	}
	return workflow.OK()
}

func validateConfig(modes []string, mdbName string, userRef *omv1.MongoDBUserRef, description string) workflow.Status {
	// validate
	if !stringutil.Contains(modes, util.SCRAM) &&
		len(modes) > 0 {
		return workflow.Failed(xerrors.Errorf("The only authentication mode supported for the %s is SCRAM-SHA", description))
	}
	if stringutil.Contains(modes, util.SCRAM) &&
		(userRef == nil || userRef.Name == "") {
		return workflow.Failed(xerrors.Errorf("MongoDB resource %s is configured to use SCRAM-SHA authentication mode, the user must be"+
			" specified using 'mongodbUserRef'", mdbName))
	}

	return workflow.OK()
}

func newUserFromSecret(data map[string]string) (api.User, error) {
	// validate
	for _, v := range []string{"Username", "Password", "FirstName", "LastName"} {
		if _, ok := data[v]; !ok {
			return api.User{}, xerrors.Errorf("%s property is missing in the admin secret", v)
		}
	}
	newUser := api.User{
		Username:  data["Username"],
		Password:  data["Password"],
		FirstName: data["FirstName"],
		LastName:  data["LastName"],
	}
	return newUser, nil
}

// managedCertificateCleanupOwners returns the issuance owners whose UID labels the
// delete sweep matches. An external AppDB is omitted: its database controller owns those certificates.
func managedCertificateCleanupOwners(opsManager *omv1.MongoDBOpsManager) []certs.CertificateOwner {
	var owners []certs.CertificateOwner
	if opsManager.IsManagedCertificateEnabled() {
		owners = append(owners, certs.NewServerCertificateOwner(opsManager, opsManager.Spec.Security.ManagedCertificate, certs.ServerCertificateOptions{
			NamingBase: opsManager.Name + "-managed-om",
		}))
	}
	if opsManager.IsInternalAppDB() && opsManager.Spec.AppDB.GetSecurity().IsManagedCertificateEnabled() {
		owners = append(owners, certs.AppDBManagedCertificateOwner(opsManager))
	}
	if opsManager.IsBackupManagedCertificateEnabled() {
		owners = append(owners, certs.NewServerCertificateOwner(opsManager, opsManager.Spec.Backup.ManagedCertificate, certs.ServerCertificateOptions{
			NamingBase: opsManager.Name + "-managed-backup",
		}))
	}
	return owners
}

// reconcileDeletion runs the finalizer lifecycle of an OpsManager that is being deleted. The
// license is released first: that call needs the running Ops Manager, which the owned-resource
// sweep removes. A failure or pending work keeps the finalizer and runs the next reconcile again;
// the finalizer is released only after the cleanup succeeded. Deletion never writes status or
// provisioning state.
func (r *OpsManagerReconciler) reconcileDeletion(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (reconcile.Result, error) {
	licenseResult, err := r.reconcileLicenseDeletion(ctx, opsManager, log)
	if err != nil || controllerutil.ContainsFinalizer(opsManager, util.OpsManagerLicenseFinalizer) {
		return licenseResult, err
	}

	if !controllerutil.ContainsFinalizer(opsManager, util.OpsManagerFinalizer) {
		return reconcile.Result{}, nil
	}

	if opsManager.IsReconciliationDisabled() {
		log.Infof("OpsManager %s/%s cleanup skipped due to %s annotation",
			opsManager.Namespace, opsManager.Name, util.DisableReconciliationAnnotation)
	} else {
		pending, err := r.finalizeDeletion(ctx, opsManager, log)
		if err != nil {
			return reconcile.Result{}, err
		}
		if pending {
			return reconcile.Result{RequeueAfter: finalizationPendingRequeue}, nil
		}
	}

	if err := r.removeFinalizer(ctx, opsManager, util.OpsManagerFinalizer, log); err != nil {
		return reconcile.Result{}, err
	}
	r.resourceWatcher.RemoveDependentWatchedResources(opsManager.ObjectKey())
	return reconcile.Result{}, nil
}

// opsManagerDeletionTarget is a member cluster that must be swept by finalization.
type opsManagerDeletionTarget struct {
	ClusterName string
	Index       int
	Client      kubernetesClient.Client
	// Legacy marks the operator's own cluster of a single-cluster resource, whose managed
	// certificate objects are removed separately from the central cluster.
	Legacy bool
}

// finalizeDeletion removes the Kubernetes dependents owned by the OpsManager resource and reports
// whether any of them is still present. It never deprovisions Ops Manager itself, and an external
// AppDB stays outside the owner scope. The member cluster targets are persisted before the first
// sweep so retries keep covering the same clusters, even when a member cluster is unavailable or a
// deployment-state ConfigMap was swept from the central cluster.
func (r *OpsManagerReconciler) finalizeDeletion(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (bool, error) {
	// Before the targets: a failure to read member-cluster state must not leave the operator-cluster secrets behind.
	owners := managedCertificateCleanupOwners(opsManager)
	var errs error
	for _, owner := range owners {
		errs = errors.Join(errs, deleteManagedCertificateObjectsInCluster(ctx, r.client, multicluster.LegacyCentralClusterName, owner, log))
	}

	store := NewStateStore[OMDeploymentState](opsManager, kube.BaseOwnerReference(opsManager), r.client)
	snapshot, err := store.ReadDeletionState(ctx)
	if err != nil && !apiErrors.IsNotFound(err) {
		return false, errors.Join(errs, err)
	}

	var targets []opsManagerDeletionTarget
	if snapshot != nil {
		// A persisted snapshot is authoritative: topology reconstruction may no longer see
		// clusters whose state ConfigMaps were swept on a previous attempt.
		targets = r.deletionTargetsFromSnapshot(snapshot)
	} else {
		targets, err = r.opsManagerDeletionTargets(ctx, opsManager, log)
		if err != nil {
			return false, errors.Join(errs, err)
		}
		if len(targets) == 0 {
			return false, errs
		}
		if _, err = r.captureDeletionState(ctx, store, opsManager, targets, log); err != nil {
			return false, errors.Join(errs, err)
		}
	}

	pending := false
	for _, target := range targets {
		if target.Client == nil {
			errs = errors.Join(errs, xerrors.Errorf("no client configured for member cluster %q", target.ClusterName))
			continue
		}
		clusterPending, err := deleteOwnedClusterResourcesForFinalization(ctx, target.Client, target.ClusterName, opsManager, log)
		if err != nil {
			errs = errors.Join(errs, xerrors.Errorf("failed deleting dependant resources in cluster %s: %w", target.ClusterName, err))
		}
		pending = pending || clusterPending
		// After the StatefulSets are gone: this removes the secrets their pods mount. A cluster that
		// is still being swept, or that cannot be reached, does not hold back the others.
		if err != nil || clusterPending || target.Legacy {
			continue
		}
		for _, owner := range owners {
			errs = errors.Join(errs, deleteManagedCertificateObjectsInCluster(ctx, target.Client, target.ClusterName, owner, log))
		}
	}
	return pending, errs
}

// opsManagerDeletionTargets enumerates the member clusters whose owner-labelled resources may still
// exist. Ops Manager and its internal AppDB share the same owner labels, so the two target lists are
// deduplicated by cluster name.
func (r *OpsManagerReconciler) opsManagerDeletionTargets(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) ([]opsManagerDeletionTarget, error) {
	var targets []opsManagerDeletionTarget
	seen := map[string]struct{}{}
	add := func(memberClusters []multicluster.MemberCluster) {
		for _, memberCluster := range memberClusters {
			if _, ok := seen[memberCluster.Name]; ok {
				continue
			}
			seen[memberCluster.Name] = struct{}{}
			targets = append(targets, opsManagerDeletionTarget{
				ClusterName: memberCluster.Name,
				Index:       memberCluster.Index,
				Client:      memberCluster.Client,
				Legacy:      memberCluster.Legacy,
			})
		}
	}

	// Resources are removed explicitly only in multi-cluster mode, where owner references cannot garbage
	// collect across clusters. A single-cluster OM can still have a multi-cluster AppDB.
	if opsManager.Spec.IsMultiCluster() {
		helper, err := NewReadOnlyOpsManagerReconcilerHelper(ctx, r, opsManager, r.memberClustersMap, log)
		if err != nil {
			return nil, xerrors.Errorf("failed to initialize OpsManager deletion helper: %w", err)
		}
		add(helper.memberClusters)
	}

	if opsManager.IsInternalAppDB() && opsManager.Spec.AppDB != nil && opsManager.Spec.AppDB.IsMultiCluster() {
		appDbHelper, err := NewReadOnlyAppDBReconcilerHelper(ctx, opsManager, r.ReconcileCommonController, r.memberClustersMap, log)
		if err != nil {
			return nil, xerrors.Errorf("failed to initialize AppDB deletion helper: %w", err)
		}
		add(appDbHelper.memberClusters)
		// The AppDB member list omits retired zero-member clusters; the persisted mapping still
		// knows their original indexes and they may own resources.
		for clusterName, index := range appDbHelper.deploymentState.ClusterMapping {
			if _, ok := seen[clusterName]; ok {
				continue
			}
			seen[clusterName] = struct{}{}
			targets = append(targets, opsManagerDeletionTarget{
				ClusterName: clusterName,
				Index:       index,
				Client:      r.deletionClusterClient(clusterName),
			})
		}
	}

	slices.SortStableFunc(targets, func(a, b opsManagerDeletionTarget) int {
		if a.Index != b.Index {
			return a.Index - b.Index
		}
		return strings.Compare(a.ClusterName, b.ClusterName)
	})
	return targets, nil
}

func (r *OpsManagerReconciler) deletionClusterClient(clusterName string) kubernetesClient.Client {
	memberClusterClient, ok := r.memberClustersMap[clusterName]
	if !ok || memberClusterClient == nil {
		return nil
	}
	return kubernetesClient.NewClient(memberClusterClient)
}

// captureDeletionState persists the cluster targets before any destructive sweep. The snapshot is
// immutable for this resource incarnation and survives sweeps of the central cluster when it is
// also a member cluster.
func (r *OpsManagerReconciler) captureDeletionState(ctx context.Context, store *StateStore[OMDeploymentState], opsManager *omv1.MongoDBOpsManager, targets []opsManagerDeletionTarget, log *zap.SugaredLogger) (*DeletionState, error) {
	if opsManager.UID == "" {
		return nil, xerrors.Errorf("cannot capture deletion targets for OpsManager %s/%s without a resource UID", opsManager.Namespace, opsManager.Name)
	}

	snapshot := &DeletionState{OwnerUID: string(opsManager.UID)}
	for _, target := range targets {
		snapshot.ClusterNames = append(snapshot.ClusterNames, target.ClusterName)
	}
	if err := store.WriteDeletionState(ctx, snapshot, log); err != nil {
		return nil, xerrors.Errorf("failed to persist deletion targets for OpsManager %s/%s: %w", opsManager.Namespace, opsManager.Name, err)
	}
	return snapshot, nil
}

func (r *OpsManagerReconciler) deletionTargetsFromSnapshot(snapshot *DeletionState) []opsManagerDeletionTarget {
	targets := make([]opsManagerDeletionTarget, 0, len(snapshot.ClusterNames))
	for _, clusterName := range snapshot.ClusterNames {
		targets = append(targets, opsManagerDeletionTarget{
			ClusterName: clusterName,
			Client:      r.deletionClusterClient(clusterName),
			Legacy:      clusterName == multicluster.LegacyCentralClusterName,
		})
	}
	return targets
}

func (r *OpsManagerReconciler) createNewAppDBReconciler(ctx context.Context, opsManager *omv1.MongoDBOpsManager, log *zap.SugaredLogger) (AppDBReconciler, error) {
	return NewAppDBReplicaSetReconciler(ctx, r.imageUrls, r.initDatabaseVersion, opsManager, r.ReconcileCommonController, r.omConnectionFactory, r.memberClustersMap, r.defaultArchitecture, r.defaultImageType, log)
}

// getAnnotationsForOpsManagerResource returns all the annotations that should be applied to the resource
// at the end of the reconciliation.
func getAnnotationsForOpsManagerResource(opsManager *omv1.MongoDBOpsManager) (map[string]string, error) {
	finalAnnotations := make(map[string]string)
	specBytes, err := json.Marshal(opsManager.Spec)
	if err != nil {
		return nil, err
	}
	finalAnnotations[util.LastAchievedSpec] = string(specBytes)
	return finalAnnotations, nil
}
