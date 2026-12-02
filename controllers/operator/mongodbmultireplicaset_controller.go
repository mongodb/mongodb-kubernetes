package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sort"

	"github.com/google/go-cmp/cmp"
	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	mdbmultiv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	rolev1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/role"
	mdbstatus "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/backup"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/deployment"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/host"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/process"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/agents"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/authentication"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connection"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	mconstruct "github.com/mongodb/mongodb-kubernetes/controllers/operator/construct/multicluster"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/create"
	enterprisepem "github.com/mongodb/mongodb-kubernetes/controllers/operator/pem"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/project"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/recovery"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/secrets"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	khandler "github.com/mongodb/mongodb-kubernetes/pkg/handler"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/annotations"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/configmap"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/container"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/service"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster/memberwatch"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/tls"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/constants"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/generate"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/stringutil"
)

// ReconcileMongoDbMultiReplicaSet reconciles a MongoDB ReplicaSet across multiple Kubernetes clusters
type ReconcileMongoDbMultiReplicaSet struct {
	*ReconcileCommonController
	omConnectionFactory           om.ConnectionFactory
	memberClusterClientsMap       map[string]kubernetesClient.Client // holds the client for each of the memberclusters(where the MongoDB ReplicaSet is deployed)
	memberClusterSecretClientsMap map[string]secrets.SecretClient
	forceEnterprise               bool
	enableClusterMongoDBRoles     bool

	imageUrls                         images.ImageUrls
	initDatabaseNonStaticImageVersion string
	databaseNonStaticImageVersion     string

	agentDebug          bool
	agentDebugImage     string
	defaultArchitecture architectures.DefaultArchitecture
	defaultImageType    architectures.ImageType

	// certManagerReadiness is used to make sure the managed-certificate path fails with
	// a clear message when certmanager is not ready, instead of trying and getting a permission error.
	certManagerReadiness certs.CertManagerReadiness
}

var _ reconcile.Reconciler = &ReconcileMongoDbMultiReplicaSet{}

func newMultiClusterReplicaSetReconciler(ctx context.Context, kubeClient client.Client, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, forceEnterprise, enableClusterMongoDBRoles, agentDebug bool, agentDebugImage string, defaultArchitecture architectures.DefaultArchitecture, defaultImageType architectures.ImageType, omFunc om.ConnectionFactory, memberClustersMap map[string]client.Client, omMetrics OMMetricsMultiplexer, certManagerReadiness certs.CertManagerReadiness) *ReconcileMongoDbMultiReplicaSet {
	clientsMap := make(map[string]kubernetesClient.Client)
	secretClientsMap := make(map[string]secrets.SecretClient)

	// extract client from each cluster object.
	for k, v := range memberClustersMap {
		clientsMap[k] = kubernetesClient.NewClient(v)
		secretClientsMap[k] = secrets.SecretClient{
			VaultClient: nil, // Vault is not supported yet on multicluster
			KubeClient:  clientsMap[k],
		}
	}

	return &ReconcileMongoDbMultiReplicaSet{
		ReconcileCommonController:         NewReconcileCommonController(ctx, kubeClient, omMetrics),
		omConnectionFactory:               omFunc,
		memberClusterClientsMap:           clientsMap,
		memberClusterSecretClientsMap:     secretClientsMap,
		forceEnterprise:                   forceEnterprise,
		imageUrls:                         imageUrls,
		initDatabaseNonStaticImageVersion: initDatabaseNonStaticImageVersion,
		databaseNonStaticImageVersion:     databaseNonStaticImageVersion,
		enableClusterMongoDBRoles:         enableClusterMongoDBRoles,
		agentDebug:                        agentDebug,
		agentDebugImage:                   agentDebugImage,
		defaultArchitecture:               defaultArchitecture,
		defaultImageType:                  defaultImageType,
		certManagerReadiness:              certManagerReadiness,
	}
}

// MongoDBMultiCluster Resource
// +kubebuilder:rbac:groups=mongodb.com,resources={mongodbmulticluster,mongodbmulticluster/status,mongodbmulticluster/finalizers},verbs=*,namespace=placeholder

// Reconcile reads that state of the cluster for a MongoDbMultiReplicaSet object and makes changes based on the state read
// and what is in the MongoDbMultiReplicaSet.Spec
func (r *ReconcileMongoDbMultiReplicaSet) Reconcile(ctx context.Context, request reconcile.Request) (res reconcile.Result, e error) {
	log := zap.S().With("MultiReplicaSet", request.NamespacedName)
	log.Info("-> MultiReplicaSet.Reconcile")

	// Fetch the MongoDBMultiCluster instance
	mrs := mdbmultiv1.MongoDBMultiCluster{}
	if reconcileResult, err := r.prepareResourceForReconciliation(ctx, request, &mrs, log); err != nil {
		if apiErrors.IsNotFound(err) {
			return workflow.Invalid("Object for reconciliation not found").ReconcileResult()
		}
		log.Errorf("error preparing resource for reconciliation: %s", err)
		return reconcileResult, err
	}

	if !mrs.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &mrs, util.MongoDBMultiClusterFinalizer, r, log)
	}

	if mrs.IsReconciliationDisabled() {
		log.Infof("MongoDBMultiCluster %s/%s reconciliation disabled by %s annotation; skipping",
			mrs.Namespace, mrs.Name, util.DisableReconciliationAnnotation)
		return reconcile.Result{}, nil
	}

	// warn if managedCertificate.client is set but not really required/used by the operator
	mrs.SetWarnings(certs.UnusedClientConfigured(&mrs))

	if err := mrs.ProcessValidationsOnReconcile(nil); err != nil {
		return r.updateStatus(ctx, &mrs, workflow.Invalid("%s", err.Error()), log)
	}
	if err := architectures.ValidateDatabaseImageType(mrs.GetAnnotations(), r.defaultArchitecture, r.defaultImageType); err != nil {
		return r.updateStatus(ctx, &mrs, workflow.Invalid("%s", err.Error()), log)
	}
	if warning := databaseContainerImageTypeAnnotationWarning(mrs.GetAnnotations(), r.defaultArchitecture); warning != "" {
		log.Warn(warning)
		mrs.AddWarningIfNotExists(mdbstatus.Warning(warning))
	}

	projectConfig, credsConfig, err := project.ReadConfigAndCredentials(ctx, r.client, r.SecretClient, &mrs, log)
	if err != nil {
		return r.updateStatus(ctx, &mrs, workflow.Failed(xerrors.Errorf("Error reading project config and credentials: %w", err)), log)
	}
	if err := r.ensureFinalizer(ctx, &mrs, util.MongoDBMultiClusterFinalizer, log); err != nil {
		return r.updateStatus(ctx, &mrs, workflow.Failed(err), log)
	}

	conn, agentAPIKey, err := connection.PrepareOpsManagerConnection(ctx, r.SecretClient, projectConfig, credsConfig, r.omConnectionFactory, mrs.Namespace, true, log)
	if err != nil {
		return r.updateStatus(ctx, &mrs, workflow.Failed(xerrors.Errorf("error establishing connection to Ops Manager: %w", err)), log)
	}
	r.EnsureOtelExporterForDeployment(conn, agentAPIKey, mrs.Status.Link, &mrs, log)

	if !architectures.IsRunningStaticArchitecture(mrs.Annotations, r.defaultArchitecture) {
		agents.UpgradeIfNeededMC(ctx, &mrs, conn)
	}

	log = log.With("MemberCluster Namespace", mrs.Namespace)

	// check if resource has failedCluster annotation and mark it as failed if automated failover is not enabled
	failedClusterNames, err := mrs.GetFailedClusterNames()
	if err != nil {
		return r.updateStatus(ctx, &mrs, workflow.Failed(err), log)
	}
	if len(failedClusterNames) > 0 && !multicluster.ShouldPerformFailover() {
		log.Warnf("Reconciling with degraded clusters; the following will be skipped this cycle: %+v (automated failover disabled)", failedClusterNames)
	}

	reconcileState, err := initializeMultiReplicaSetStateStore(ctx, r.client, &mrs, false, log)
	if err != nil {
		return r.updateStatus(ctx, &mrs, workflow.Failed(xerrors.Errorf("Failed to initialize the deployment state: %w", err)), log)
	}
	lastSpec := reconcileState.deployment.LastAchievedSpec

	if mrs.IsRoleAppDB() {
		ownershipStatus := r.ensureAppDBStatefulSetOwnershipAll(ctx, &mrs, lastSpec, log)
		if !ownershipStatus.IsOK() {
			return r.updateStatus(ctx, &mrs, ownershipStatus, log)
		}

		if err := r.claimAppDBRoleSecrets(ctx, &mrs); err != nil {
			return r.updateStatus(ctx, &mrs, workflow.Failed(err), log)
		}
	}

	r.SetupCommonWatchers(&mrs, nil, nil, mrs.Name)
	r.watchUserClientCertificateSecrets(ctx, &mrs, log)

	// When managedCertificate is enabled, issue and wait for the cert-manager Certificates,
	// and copy the operator-owned CA bundles into the member clusters (the pods there mount them).
	// This mirrors the single cluster replica set and sharded  paths.
	if mrs.GetSecurity().IsManagedCertificateEnabled() {
		if !r.certManagerReadiness.Ready {
			return r.updateStatus(ctx, &mrs, workflow.Failed(xerrors.New(
				r.certManagerReadiness.UnavailableMessage())), log)
		}
		// make sure the operator is configured to allow the issuers the resource points at.
		if err := r.certManagerReadiness.ValidateManagedCertificateIssuers(mrs.GetSecurity(), ""); err != nil {
			return r.updateStatus(ctx, &mrs, workflow.Failed(err), log)
		}
		if status := r.ensureManagedCertificates(ctx, &mrs, lastSpec, log); !status.IsOK() {
			return r.updateStatus(ctx, &mrs, status, log)
		}
	}

	// If tls is enabled we need to configure the "processes" array in opsManager/Cloud Manager with the
	// correct tlsCertPath, with the new tls design, this path has the certHash in it(so that cert can be rotated
	// without pod restart).
	tlsCertPath := ""
	internalClusterCertPath := ""
	if mrs.Spec.Security.IsTLSEnabled() {
		certSecretName := mrs.Spec.GetSecurity().MemberCertificateSecretName(mrs.Name)
		internalClusterCertSecretName := mrs.Spec.GetSecurity().InternalClusterAuthSecretName(mrs.Name)
		// TODO: check if it makes sense to define funcs reading hash in the common controller. See agentCertHashAndPath for a reference.
		tlsCertHash := enterprisepem.ReadHashFromSecret(ctx, r.SecretClient, mrs.Namespace, certSecretName, "", log)
		internalClusterCertHash := enterprisepem.ReadHashFromSecret(ctx, r.SecretClient, mrs.Namespace, internalClusterCertSecretName, "", log)

		if internalClusterCertHash != "" {
			internalClusterCertPath = fmt.Sprintf("%s%s", util.InternalClusterAuthMountPath, internalClusterCertHash)
		}

		if tlsCertHash != "" {
			tlsCertPath = fmt.Sprintf("%s/%s", util.TLSCertMountPath, tlsCertHash)
		}
	}

	agentCertSecretName := mrs.GetSecurity().AgentClientCertificateSecretName(mrs.GetName())
	agentCertHash, agentCertPath := r.agentCertHashAndPath(ctx, log, mrs.Namespace, agentCertSecretName, "")
	// During handover the inherited AppDB agents still read a local config. All member
	// clusters must switch to the new agent template before waiting for them in Ops Manager.
	adoptingManagedTLS := mrs.GetSecurity().IsManagedCertificateEnabled() && ((lastSpec == nil && mrs.IsRoleAppDB()) ||
		(lastSpec != nil && mdb.IsMigratingToManagedCertificate(lastSpec.GetSecurity(), mrs.GetSecurity())))
	var publishAutomationConfigFirst, managedCABundleChange bool
	if !adoptingManagedTLS {
		publishAutomationConfigFirst, managedCABundleChange, err = r.publishAutomationConfigFirstMultiCluster(ctx, &mrs, lastSpec, log)
		if err != nil {
			return r.updateStatus(ctx, &mrs, workflow.Failed(err), log)
		}
	}
	rollingBackMigration, status := r.unfinishedMigrationRollback(ctx, &mrs, lastSpec, log)
	if !status.IsOK() {
		return r.updateStatus(ctx, &mrs, status, log)
	}

	// Recovery prevents some deadlocks that can occur during reconciliation, e.g. the setting of an incorrect automation
	// configuration and a subsequent attempt to overwrite it later, the operator would be stuck in Pending phase.
	// See CLOUDP-189433 and CLOUDP-229222 for more details.
	if !adoptingManagedTLS && !managedCABundleChange && recovery.ShouldTriggerRecovery(mrs.Status.Phase != mdbstatus.PhaseRunning, mrs.Status.LastTransition) {
		log.Warnf("Triggering Automatic Recovery. The MongoDB resource %s/%s is in %s state since %s", mrs.Namespace, mrs.Name, mrs.Status.Phase, mrs.Status.LastTransition)
		automationConfigError := r.updateOmDeploymentRs(ctx, conn, &mrs, reconcileState.deployment, agentCertPath, tlsCertPath, internalClusterCertPath, true, true, false, log)
		reconcileStatus := r.reconcileMemberResources(ctx, &mrs, lastSpec, reconcileState.deployment.LastConfiguredRoles, log, conn, projectConfig, agentCertHash, agentCertPath)
		if !reconcileStatus.IsOK() {
			log.Errorf("Recovery failed because of reconcile errors, %v", reconcileStatus)
		}
		if automationConfigError != nil {
			log.Errorf("Recovery failed because of Automation Config update errors, %w", automationConfigError)
		}
	}

	updateAutomationConfig := func(waitForReadyState bool) workflow.Status {
		// Going back from an unfinished migration, the first update doesn't fail when the agents don't reach
		// goal state: they may be stuck on the managed files, and only this update, which names the legacy
		// files again, gets them going. Like recovery, it waits the usual time and then writes anyway.
		skipAgentWaits := rollingBackMigration && !waitForReadyState
		if err := r.updateOmDeploymentRs(ctx, conn, &mrs, reconcileState.deployment, agentCertPath, tlsCertPath, internalClusterCertPath, false, waitForReadyState, skipAgentWaits, log); err != nil {
			return workflow.Failed(err)
		}
		return workflow.OK()
	}
	reconcileStatefulSets := func() workflow.Status {
		st := r.reconcileMemberResources(ctx, &mrs, lastSpec, reconcileState.deployment.LastConfiguredRoles, log, conn, projectConfig, agentCertHash, agentCertPath)
		if !st.IsOK() {
			r.logAgentErrors(ctx, &mrs, conn, log)
		}
		return st
	}

	// Going back from an unfinished migration takes the same steps as a managed CA change: update the
	// automation config without waiting, roll the pods, then update it again and wait.
	status = reconcileDatabaseRollout(publishAutomationConfigFirst, managedCABundleChange || rollingBackMigration, updateAutomationConfig, reconcileStatefulSets)

	if !status.IsOK() {
		return r.updateStatus(ctx, &mrs, status, log)
	}

	finalMemberIds, err := om.GetReplicaSetMemberIds(ctx, conn)
	if err != nil {
		return r.updateStatus(ctx, &mrs, workflow.Failed(err), log)
	}

	// The list is computed once, before the state is saved: the state then holds the next scaling step,
	// but the resource is ready only if this reconcile reached the desired list.
	achievedSpecList, err := mrs.GetClusterSpecItems(lastSpec)
	if err != nil {
		return r.updateStatus(ctx, &mrs, workflow.Failed(err), log)
	}

	mrs.Status.FeatureCompatibilityVersion = mrs.CalculateFeatureCompatibilityVersion(reconcileState.deployment.LastAppliedFCV)
	if err := r.saveLastAchievedSpec(ctx, mrs, reconcileState, achievedSpecList, finalMemberIds, log); err != nil {
		return r.updateStatus(ctx, &mrs, workflow.Failed(xerrors.Errorf("Failed to save the deployment state: %w", err)), log)
	}

	desiredSpecList := mrs.GetDesiredSpecList()
	needToRequeue := !clusterSpecListsEqual(achievedSpecList, desiredSpecList)
	if needToRequeue {
		return r.updateStatus(ctx, &mrs, workflow.Pending("MongoDBMultiCluster deployment is not yet ready, requeuing reconciliation."), log)
	}

	// The members are now running with the widened trust bundle (the reconcile above published it
	// and waited for the agents), so a leaf can safely move to a rotated self-signed CA. The gate
	// covers OnDelete StatefulSets and any still-declared member cluster that is unreachable.
	managedCABundleRolled, err := r.managedCABundleRolloutComplete(ctx, &mrs, lastSpec)
	if err != nil {
		log.Warnf("Deferring the managed certificate re-issue: %s", err)
	}
	if err != nil || !managedCABundleRolled {
		return r.updateStatus(ctx, &mrs, workflow.Pending("Waiting for every declared member cluster to roll onto the managed CA bundle before re-issuing certificates"), log)
	}
	if mrs.GetSecurity().IsManagedCertificateEnabled() {
		if allOpts, err := r.managedCertOptions(&mrs, lastSpec); err != nil {
			log.Warnf("Failed to build the managed certificate options to re-issue certificates after a self-signed CA rotation: %s", err)
		} else if err := certs.ReissueLeavesOnRotatedSelfSignedCA(ctx, r.client, &mrs, allOpts, log); err != nil {
			log.Warnf("Failed to re-issue certificates after a self-signed CA rotation: %s", err)
		}
	}

	log.Infow("Finished reconciliation for MultiReplicaSet", "Spec", mrs.Spec, "Status", mrs.Status)
	return r.updateStatus(ctx, &mrs, workflow.OK(), log, mdbstatus.NewBaseUrlOption(deployment.Link(conn.BaseURL(), conn.GroupID())), mdbstatus.NewPVCsStatusOptionEmptyStatus())
}

// publishAutomationConfigFirstMultiCluster returns a boolean indicating whether Ops Manager
// needs to be updated before the StatefulSets are created for this resource.
func (r *ReconcileMongoDbMultiReplicaSet) publishAutomationConfigFirstMultiCluster(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec, log *zap.SugaredLogger) (bool, bool, error) {
	serverHash, clientHash, err := managedDatabaseCABundleHashes(ctx, r.client, mrs.Spec.GetSecurity(), mrs.Name, mrs.Namespace)
	if err != nil {
		return false, false, err
	}
	managedCABundleChange, err := r.managedCABundleHashChangedInMemberClusters(ctx, mrs, lastAchieved, serverHash, clientHash)
	if err != nil {
		return false, false, err
	}

	if architectures.IsRunningStaticArchitecture(mrs.Annotations, r.defaultArchitecture) {
		if mrs.IsInChangeVersion(lastAchieved) {
			return true, managedCABundleChange, nil
		}
	}

	scalingDown, err := isScalingDown(mrs, lastAchieved)
	if err != nil {
		return false, false, xerrors.Errorf("failed determining if the resource is scaling down: %w", err)
	}

	if scalingDown {
		log.Infof("Scaling down in progress, updating Ops Manager state first.")
		return true, managedCABundleChange, nil
	}

	if managedCABundleChange {
		log.Debug("Managed CA bundle changed. automationConfig needs to be updated before the StatefulSets")
		return true, true, nil
	}

	firstStatefulSet, err := r.firstStatefulSet(ctx, mrs)
	if err != nil {
		if apiErrors.IsNotFound(err) {
			// No need to publish state as this is a new StatefulSet
			log.Debugf("New StatefulSet %s", firstStatefulSet.GetName())
			return false, false, nil
		}
		return false, false, err
	}

	databaseContainer := container.GetByName(util.DatabaseContainerName, firstStatefulSet.Spec.Template.Spec.Containers)
	if databaseContainer == nil {
		// The StatefulSet we found is not one this operator renders for this resource, so there are no
		// mounts to compare; publishing the automation config first cannot be decided from it.
		return false, false, nil
	}
	volumeMounts := databaseContainer.VolumeMounts
	if mrs.Spec.Security != nil {
		if !mrs.Spec.Security.IsTLSEnabled() && statefulset.VolumeMountWithNameExists(volumeMounts, util.SecretVolumeName) {
			log.Debug("About to set `security.tls.enabled` to false. automationConfig needs to be updated first")
			return true, false, nil
		}

		// Skipped in managed-certificate mode: there tls.CA (mrs.Spec.Security.TLSConfig.CA) is always empty
		// because the operator owns the CA, and the operator-managed CA bundle is mounted under the same volume name,
		// so this would match on every reconcile. Publishing the config first there breaks scaling, because the config
		// is pushed with the new member before the StatefulSet that creates that member is scaled, and the wait for
		// the new member's agent then fails.
		if !mrs.Spec.Security.IsManagedCertificateEnabled() && mrs.Spec.Security.TLSConfig.CA == "" && statefulset.VolumeMountWithNameExists(volumeMounts, tls.ConfigMapVolumeCAName) {
			log.Debug("About to set `security.tls.CA` to empty. automationConfig needs to be updated first")
			return true, false, nil
		}
	}

	return false, false, nil
}

// unfinishedMigrationRollback reports whether the customer removed managedCertificate before the
// migration from legacy TLS reached Running, which is the case when the StatefulSet in any reachable
// member cluster still mounts operator-managed certificates. If so, it makes sure it is safe to go
// back in every reachable member cluster, where the -pem secrets are.
func (r *ReconcileMongoDbMultiReplicaSet) unfinishedMigrationRollback(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, lastSpec *mdbmultiv1.MongoDBMultiSpec, log *zap.SugaredLogger) (bool, workflow.Status) {
	if lastSpec == nil {
		return false, workflow.OK()
	}
	clusterSpecList, err := mrs.GetClusterSpecItems(lastSpec)
	if err != nil {
		return false, workflow.Failed(err)
	}
	failed, err := mrs.GetFailedClusterNames()
	if err != nil {
		return false, workflow.Failed(err)
	}

	var reachable []string
	rollingBack := false
	for _, item := range clusterSpecList {
		if stringutil.Contains(failed, item.ClusterName) {
			continue
		}
		clusterClient, ok := r.memberClusterClientsMap[item.ClusterName]
		if !ok {
			continue
		}
		reachable = append(reachable, item.ClusterName)
		sts, err := clusterClient.GetStatefulSet(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))))
		if apiErrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return false, workflow.Failed(err)
		}
		if isUnfinishedMigrationRollback(lastSpec.GetSecurity(), mrs.GetSecurity(), sts) {
			rollingBack = true
		}
	}
	if !rollingBack {
		return false, workflow.OK()
	}

	log.Info("managedCertificate was removed before the migration finished: going back to the legacy certificates, updating the automation config before the pods")
	for _, clusterName := range reachable {
		if err := certs.VerifyManagedPEMSecretsKeepLegacy(ctx, r.memberClusterSecretClientsMap[clusterName], mrs.Namespace, mrs.Name, mrs.Name, mrs.GetSecurity()); err != nil {
			return true, workflow.Failed(xerrors.Errorf("member cluster %s: %w", clusterName, err))
		}
	}
	return true, workflow.OK()
}

// managedCABundleHashChangedInMemberClusters reports whether any reachable member-cluster
// StatefulSet still carries a different managed CA bundle hash than the desired one. An unreachable
// cluster cannot be compared here; the rollout gate before leaf re-issue covers it.
func (r *ReconcileMongoDbMultiReplicaSet) managedCABundleHashChangedInMemberClusters(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec, serverHash, clientHash string) (bool, error) {
	if serverHash == "" && clientHash == "" {
		return false, nil
	}
	clusterSpecList, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return false, err
	}
	failed, err := mrs.GetFailedClusterNames()
	if err != nil {
		return false, err
	}
	for _, item := range clusterSpecList {
		if item.Members == 0 || stringutil.Contains(failed, item.ClusterName) {
			continue
		}
		clusterClient, ok := r.memberClusterClientsMap[item.ClusterName]
		if !ok {
			continue
		}
		sts, err := clusterClient.GetStatefulSet(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))))
		if err != nil {
			if apiErrors.IsNotFound(err) {
				continue
			}
			return false, err
		}
		if managedCABundleChangeOnManagedStatefulSet(sts, serverHash, clientHash) {
			return true, nil
		}
	}
	return false, nil
}

// managedCABundleRolloutComplete reports whether every pod in every declared member cluster,
// reachable or not, already carries the desired managed CA bundle hashes. An unreachable cluster
// keeps the leaf re-issue deferred until it is back and its StatefulSet has rolled.
func (r *ReconcileMongoDbMultiReplicaSet) managedCABundleRolloutComplete(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec) (bool, error) {
	serverHash, clientHash, err := managedDatabaseCABundleHashes(ctx, r.client, mrs.Spec.GetSecurity(), mrs.Name, mrs.Namespace)
	if err != nil {
		return false, err
	}
	if serverHash == "" && clientHash == "" {
		return true, nil
	}
	clusterSpecList, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return false, err
	}
	failed, err := mrs.GetFailedClusterNames()
	if err != nil {
		return false, err
	}
	for _, item := range clusterSpecList {
		if item.Members == 0 {
			continue
		}
		clusterClient, ok := r.memberClusterClientsMap[item.ClusterName]
		if !ok || stringutil.Contains(failed, item.ClusterName) {
			return false, nil
		}
		rolled, err := managedCABundlePodsRolled(ctx, clusterClient, mrs.Namespace,
			mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName)), serverHash, clientHash)
		if err != nil {
			return false, err
		}
		if !rolled {
			return false, nil
		}
	}
	return true, nil
}

// isScalingDown returns true if the MongoDBMultiCluster is attempting to scale down.
func isScalingDown(mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec) (bool, error) {
	desiredSpec := mrs.Spec.GetClusterSpecList()

	specThisReconciliation, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return false, err
	}

	if len(desiredSpec) < len(specThisReconciliation) {
		return true, nil
	}

	for i := range specThisReconciliation {
		specItem := desiredSpec[i]
		reconciliationItem := specThisReconciliation[i]

		if specItem.Members < reconciliationItem.Members {
			// when failover is happening, the clusterspec list will always have fewer members
			// than the specs for the reconcile.
			if _, ok := mdbmultiv1.HasClustersToFailOver(mrs.Annotations); ok {
				return false, nil
			}
			return true, nil
		}

	}

	return false, nil
}

func (r *ReconcileMongoDbMultiReplicaSet) firstStatefulSet(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster) (appsv1.StatefulSet, error) {
	// We want to get an existing statefulset, so we should fetch the client from "mrs.Spec.ClusterSpecList.ClusterSpecs"
	// instead of mrs.GetClusterSpecItems, since the later returns the effective clusterspecs, which might return
	// clusters which have been removed and do not have a running statefulset.
	items := mrs.Spec.ClusterSpecList
	var firstMemberClient kubernetesClient.Client
	var firstMemberIdx int
	foundOne := false
	for idx, item := range items {
		client, ok := r.memberClusterClientsMap[item.ClusterName]
		if ok {
			firstMemberClient = client
			firstMemberIdx = idx
			foundOne = true
			break
		}
	}
	if !foundOne {
		return appsv1.StatefulSet{}, xerrors.Errorf("was not able to find given member clusters in client map")
	}
	stsName := kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(mrs.ClusterNum(items[firstMemberIdx].ClusterName)))

	firstStatefulSet, err := firstMemberClient.GetStatefulSet(ctx, stsName)
	if err != nil {
		if apiErrors.IsNotFound(err) {
			return firstStatefulSet, err
		}
		return firstStatefulSet, xerrors.Errorf("error getting StatefulSet %s: %w", stsName, err)
	}
	return firstStatefulSet, err
}

// reconcileMemberResources handles the synchronization of kubernetes resources, which can be statefulsets, services etc.
// All the resources required in the k8s cluster (as opposed to the automation config) for creating the replicaset
// should be reconciled in this method.
func (r *ReconcileMongoDbMultiReplicaSet) reconcileMemberResources(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec, previousRoles []string, log *zap.SugaredLogger, conn om.Connection, projectConfig mdb.ProjectConfig, agentCertHash, agentCertPath string) workflow.Status {
	err := r.reconcileServices(ctx, log, mrs, lastAchieved)
	if err != nil {
		return workflow.Failed(err)
	}

	// create configmap with the hostname-override
	err = r.reconcileHostnameOverrideConfigMap(ctx, log, *mrs, lastAchieved)
	if err != nil {
		return workflow.Failed(err)
	}

	// Copy over OM CustomCA if specified in project config
	if projectConfig.SSLMMSCAConfigMap != "" {
		err = r.reconcileOMCAConfigMap(ctx, log, *mrs, lastAchieved, projectConfig.SSLMMSCAConfigMap)
		if err != nil {
			return workflow.Failed(err)
		}
	}

	// Ensure custom roles are created in OM
	if status := r.ensureRoles(ctx, mrs.Spec.DbCommonSpec, r.enableClusterMongoDBRoles, conn, kube.ObjectKeyFromApiObject(mrs), previousRoles, log); !status.IsOK() {
		return status
	}

	return r.reconcileStatefulSets(ctx, mrs, lastAchieved, log, conn, projectConfig, agentCertHash, agentCertPath)
}

func (r *ReconcileMongoDbMultiReplicaSet) validateAppDBForwardMigration(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, item mdb.ClusterSpecItem, sts appsv1.StatefulSet, secretGetter secret.Getter, log *zap.SugaredLogger) workflow.Status {
	if sts.Annotations[util.AppDBMigrationReadyAnnotation] != trueString {
		return workflow.OK()
	}

	if wasTLSSecretMounted(ctx, secretGetter, sts, mdb.MongoDB{ObjectMeta: metav1.ObjectMeta{Namespace: mrs.Namespace}}, log) {
		if !mrs.Spec.Security.IsTLSEnabled() {
			return workflow.Invalid(appDBForwardMigrationViolationFmt, "spec.security.tls.enabled must remain true")
		}
		if caVolume, err := getVolumeFromStatefulSet(sts, tls.ConfigMapVolumeCAName); err == nil && specCAConfigMapName(mrs.Name, mrs.GetSecurity()) != caVolume.ConfigMap.Name {
			return workflow.Invalid(appDBForwardMigrationViolationFmt, fmt.Sprintf("spec.security.tls.ca must reference ConfigMap %q", caVolume.ConfigMap.Name))
		}
	}

	if sts.Spec.Replicas != nil && item.Members != int(*sts.Spec.Replicas) {
		return workflow.Invalid(appDBForwardMigrationViolationFmt, fmt.Sprintf("spec.members must remain %d", *sts.Spec.Replicas))
	}

	return workflow.OK()
}

func (r *ReconcileMongoDbMultiReplicaSet) reclaimAppDBStatefulsetOwnership(ctx context.Context, memberClient client.Client, mrs *mdbmultiv1.MongoDBMultiCluster, sts appsv1.StatefulSet) error {
	sts.Labels = merge.StringToStringMap(sts.Labels, mrs.GetOwnerLabels())
	delete(sts.Annotations, util.AppDBReverseMigrationReadyAnnotation)
	if err := memberClient.Update(ctx, &sts); err != nil {
		return xerrors.Errorf("failed to reclaim StatefulSet %s: %w", sts.GetName(), err)
	}

	return nil
}

func (r *ReconcileMongoDbMultiReplicaSet) releaseAppDBStatefulsetOwnership(ctx context.Context, memberClient client.Client, mrs *mdbmultiv1.MongoDBMultiCluster, sts appsv1.StatefulSet) error {
	delete(sts.Labels, util.MongoDBMultiClusterResourceOwnerLabel)
	if err := memberClient.Update(ctx, &sts); err != nil {
		return xerrors.Errorf("failed to strip OwnerReferences from StatefulSet %s: %w", sts.GetName(), err)
	}

	return nil
}

// ensureAppDBStatefulSetOwnershipAll arbitrates the AppDB StatefulSet ownership in every member cluster
// and merges the per-cluster statuses. The AppDB is a single logical deployment, so the merged status
// decides whether credential handover and StatefulSet reconciliation may proceed.
func (r *ReconcileMongoDbMultiReplicaSet) ensureAppDBStatefulSetOwnershipAll(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec, log *zap.SugaredLogger) workflow.Status {
	clusterSpecList, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return workflow.Failed(xerrors.Errorf("failed to read cluster spec list: %w", err))
	}

	failedClusterNames, err := mrs.GetFailedClusterNames()
	if err != nil {
		log.Errorf("failed retrieving list of failed clusters: %s", err.Error())
	}

	var aggregated workflow.Status = workflow.OK()
	for _, item := range clusterSpecList {
		if stringutil.Contains(failedClusterNames, item.ClusterName) {
			log.Warnf(fmt.Sprintf("failed to arbitrate AppDB ownership: cluster %s is marked as failed", item.ClusterName))
			continue
		}

		memberClient, ok := r.memberClusterClientsMap[item.ClusterName]
		if !ok {
			return workflow.Failed(xerrors.Errorf("failed to arbitrate AppDB ownership: cluster %s missing from client map", item.ClusterName))
		}

		aggregated = aggregated.Merge(r.ensureAppDBStatefulSetOwnership(ctx, mrs, item, memberClient, r.memberClusterSecretClientsMap[item.ClusterName], log))
	}

	return aggregated
}

func (r *ReconcileMongoDbMultiReplicaSet) ensureAppDBStatefulSetOwnership(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, item mdb.ClusterSpecItem, memberClient client.Client, secretGetter secret.Getter, log *zap.SugaredLogger) workflow.Status {
	if memberClient == nil {
		return workflow.Failed(xerrors.Errorf("member cluster %s client is not available", item.ClusterName))
	}

	clusterNum := mrs.ClusterNum(item.ClusterName)
	sts := appsv1.StatefulSet{}
	if err := memberClient.Get(ctx, kube.ObjectKey(mrs.Namespace, mrs.MultiStatefulsetName(clusterNum)), &sts); err != nil {
		if apiErrors.IsNotFound(err) {
			return workflow.OK()
		}
		return workflow.Failed(xerrors.Errorf("failed to fetch StatefulSet during ownership check: %w", err))
	}

	ownershipLabels := util.GetOwnershipLabels(sts.Labels)
	currentOwner := mrs.GetOwnerLabels()[util.MongoDBMultiClusterResourceOwnerLabel]

	if validationStatus := r.validateAppDBForwardMigration(ctx, mrs, item, sts, secretGetter, log); !validationStatus.IsOK() {
		return validationStatus
	}

	if sts.Annotations[util.AppDBMigrationReadyAnnotation] == trueString {
		if len(ownershipLabels) == 0 {
			if err := r.reclaimAppDBStatefulsetOwnership(ctx, memberClient, mrs, sts); err != nil {
				return workflow.Failed(err)
			}
			return workflow.OK()
		}

		if ownershipLabels[util.MongoDBMultiClusterResourceOwnerLabel] == currentOwner {
			return workflow.OK()
		}

		return workflow.Pending("Cannot take ownership of the AppDB Statefulset: it has other owner")
	}

	if sts.Annotations[util.AppDBReverseMigrationReadyAnnotation] == trueString {
		if ownershipLabels[util.MongoDBMultiClusterResourceOwnerLabel] == currentOwner {
			if err := r.releaseAppDBStatefulsetOwnership(ctx, memberClient, mrs, sts); err != nil {
				return workflow.Failed(err)
			}
		}
		return workflow.Pending("This AppDB resource is under Reverse Migration to Ops Manager CR")
	}

	if ownershipLabels[util.MongoDBMultiClusterResourceOwnerLabel] != currentOwner {
		return workflow.Pending("Cannot take ownership of the AppDB Statefulset: Configure spec.externalApplicationDatabaseRef under Ops Manager CR or delete this resource")
	}

	return workflow.OK()
}

func (r *ReconcileMongoDbMultiReplicaSet) ensureAppDBRoleUser(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, conn om.Connection) error {
	if !mrs.IsRoleAppDB() {
		return nil
	}

	secretName := omv1.OpsManagerUserPasswordSecretName(mrs.Name)
	secretObjectKey := kube.ObjectKey(mrs.Namespace, secretName)

	password, err := secret.ReadKey(ctx, r.SecretClient, util.OpsManagerPasswordKey, secretObjectKey)
	if err != nil && !secret.SecretNotExist(err) {
		return xerrors.Errorf("failed to read password secret %s: %w", secretName, err)
	}
	if password == "" {
		password, err = generate.RandomFixedLengthStringOfSize(20)
		if err != nil {
			return xerrors.Errorf("failed to generate password: %w", err)
		}
	}

	newSecret := secret.Builder().
		SetName(secretName).
		SetNamespace(mrs.Namespace).
		SetField(util.OpsManagerPasswordKey, password).
		SetOwnerReferences(kube.BaseOwnerReference(mrs)).
		Build()
	if err := secret.CreateOrUpdateIfNeeded(ctx, r.SecretClient, newSecret); err != nil {
		return xerrors.Errorf("failed to create/update password secret: %w", err)
	}

	return conn.ReadUpdateAutomationConfig(ctx, func(ac *om.AutomationConfig) error {
		omUser := om.MongoDBUser{
			Username:                   util.OpsManagerMongoDBUserName,
			Database:                   util.DefaultUserDatabase,
			Roles:                      []*om.Role{},
			AuthenticationRestrictions: []string{},
			Mechanisms:                 []string{},
		}
		for _, role := range omv1.AppDBUserRoles {
			omUser.AddRole(&om.Role{Role: role.Name, Database: role.Database})
		}
		if _, err := authentication.ConfigureScramCredentials(&omUser, password, ac); err != nil {
			return xerrors.Errorf("error generating SCRAM credentials for %s: %w", util.OpsManagerMongoDBUserName, err)
		}
		ac.Auth.EnsureUser(omUser)
		return nil
	}, zap.S())
}

func (r *ReconcileMongoDbMultiReplicaSet) ensureAppDBRoleKeyfile(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, conn om.Connection) error {
	if !mrs.IsRoleAppDB() {
		return nil
	}

	secretName := fmt.Sprintf("%s-keyfile", mrs.Name)
	secretObjectKey := kube.ObjectKey(mrs.Namespace, secretName)

	sharedKey, err := secret.ReadKey(ctx, r.SecretClient, constants.AgentKeyfileKey, secretObjectKey)
	if err != nil && !secret.SecretNotExist(err) {
		return xerrors.Errorf("failed to read keyfile secret %s: %w", secretName, err)
	}

	var projectKey string
	if err := conn.ReadUpdateAutomationConfig(ctx, func(ac *om.AutomationConfig) error {
		if sharedKey != "" {
			ac.Auth.Key = sharedKey
			return nil
		}
		if err := ac.EnsureKeyFileContents(); err != nil {
			return xerrors.Errorf("failed to ensure keyfile contents: %w", err)
		}
		projectKey = ac.Auth.Key
		return nil
	}, zap.S()); err != nil {
		return err
	}
	if sharedKey == "" {
		sharedKey = projectKey
	}

	newSecret := secret.Builder().
		SetName(secretName).
		SetNamespace(mrs.Namespace).
		SetField(constants.AgentKeyfileKey, sharedKey).
		SetOwnerReferences(kube.BaseOwnerReference(mrs)).
		Build()
	if err := secret.CreateOrUpdateIfNeeded(ctx, r.SecretClient, newSecret); err != nil {
		return xerrors.Errorf("failed to create/update keyfile secret: %w", err)
	}

	return nil
}

func (r *ReconcileMongoDbMultiReplicaSet) claimAppDBRoleSecrets(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster) error {
	passwordSecretName := omv1.OpsManagerUserPasswordSecretName(mrs.Name)
	keyfileSecretName := fmt.Sprintf("%s-keyfile", mrs.Name)

	for _, name := range []string{passwordSecretName, keyfileSecretName} {
		if err := r.claimSecretForCR(ctx, mrs, name); err != nil {
			return xerrors.Errorf("failed to claim secret %s: %w", name, err)
		}
	}

	return nil
}

func (r *ReconcileMongoDbMultiReplicaSet) claimSecretForCR(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, name string) error {
	s, err := r.GetSecret(ctx, kube.ObjectKey(mrs.Namespace, name))
	if err != nil {
		if secret.SecretNotExist(err) {
			return nil
		}

		return xerrors.Errorf("failed to fetch secret %s while claiming ownership: %w", name, err)
	}

	for _, ref := range s.OwnerReferences {
		if ref.UID == mrs.UID {
			return nil
		}
	}

	s.OwnerReferences = kube.BaseOwnerReference(mrs)
	if err := r.UpdateSecret(ctx, s); err != nil {
		return xerrors.Errorf("failed to claim secret %s: %w", name, err)
	}

	return nil
}

func (r *ReconcileMongoDbMultiReplicaSet) reconcileStatefulSets(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec, log *zap.SugaredLogger, conn om.Connection, projectConfig mdb.ProjectConfig, agentCertHash, agentCertPath string) workflow.Status {
	clusterSpecList, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return workflow.Failed(xerrors.Errorf("failed to read cluster spec list: %w", err))
	}
	failedClusterNames, err := mrs.GetFailedClusterNames()
	if err != nil {
		log.Errorf("failed retrieving list of failed clusters: %s", err.Error())
	}

	automationConfig, err := conn.ReadAutomationConfig(ctx)
	if err != nil {
		return workflow.Failed(xerrors.Errorf("Failed to retrieve current automation config: %w", err))
	}

	currentAgentAuthMode := automationConfig.GetAgentAuthMode()
	processes := automationConfig.Deployment.GetAllProcessNames()
	// If we don't have processes defined yet, that means we are in the first deployment, and we can deploy all
	// stateful-sets in parallel.
	scalingFirstTime := len(processes) == 0

	managedServerCABundleHash, managedClientCABundleHash, err := managedDatabaseCABundleHashes(ctx, r.client, mrs.Spec.GetSecurity(), mrs.Name, mrs.Namespace)
	if err != nil {
		return workflow.Failed(err)
	}

	// When migrating to managed certificates from legacy TLS management, make sure the correct membership/agent subject
	// is configured in the CR. Configured subjects must match the subject of legacy certificates to make sure mongod membership
	// identification works as expected. If the condition is not met, an error is returned with expected subject values.
	// The certificates are read from the  central cluster, where the user created them.
	if lastAchieved != nil && mdb.IsMigratingToManagedCertificate(lastAchieved.GetSecurity(), mrs.GetSecurity()) {
		if status := certs.VerifyMigrationSubjects(ctx, r.client, mrs, lastAchieved.GetSecurity(), mrs.Name, log); !status.IsOK() {
			return status
		}
		// Refuse a migration that would leave the CA the deployment trusts today out of the trust
		// bundle, which would make its members reject each other while they restart.
		if status := certs.VerifyMigrationTrustsLegacyCA(ctx, r.client, mrs, lastAchieved.GetSecurity(), []string{mrs.Name}, log); !status.IsOK() {
			return status
		}
	}

	var workflowStatus workflow.Status = workflow.OK()
	for _, item := range clusterSpecList {
		if stringutil.Contains(failedClusterNames, item.ClusterName) {
			log.Warnf(fmt.Sprintf("failed to reconcile statefulset: cluster %s is marked as failed", item.ClusterName))
			continue
		}

		memberClient, ok := r.memberClusterClientsMap[item.ClusterName]
		if !ok {
			log.Warnf(fmt.Sprintf("failed to reconcile statefulset: cluster %s missing from client map", item.ClusterName))
			continue
		}
		secretMemberClient := r.memberClusterSecretClientsMap[item.ClusterName]
		replicasThisReconciliation, err := getMembersForClusterSpecItemThisReconciliation(mrs, lastAchieved, item)
		clusterNum := mrs.ClusterNum(item.ClusterName)
		if err != nil {
			return workflow.Failed(err)
		}

		// Copy over the CA config map if it exists on the central cluster
		caConfigMapName := mrs.Spec.Security.TLSConfig.CA
		if caConfigMapName != "" {
			cm, err := r.client.GetConfigMap(ctx, kube.ObjectKey(mrs.Namespace, caConfigMapName))
			if err != nil {
				return workflow.Failed(xerrors.Errorf("Expected CA ConfigMap not found on central cluster: %s", caConfigMapName))
			}

			memberCm := configmap.Builder().SetName(caConfigMapName).SetNamespace(mrs.Namespace).SetData(cm.Data).Build()
			err = configmap.CreateOrUpdate(ctx, memberClient, memberCm)

			if err != nil && !apiErrors.IsAlreadyExists(err) {
				return workflow.Failed(xerrors.Errorf("Failed to sync CA ConfigMap in cluster: %s, err: %w", item.ClusterName, err))
			}
		}

		// When migrating to managed certificates from legacy TLS management, keep the legacy certificate files in the new -pem secrets,
		// so the restarted pods still have the files the automation config (old) names until it is updated.
		if lastAchieved != nil && mdb.IsMigratingToManagedCertificate(lastAchieved.GetSecurity(), mrs.GetSecurity()) {
			if err := certs.SeedManagedPEMSecretsFromLegacy(ctx, secretMemberClient, mrs.Namespace, mrs.Name, mrs.Name, lastAchieved.GetSecurity(), mrs.GetSecurity(), log); err != nil {
				return workflow.Failed(err)
			}
		}

		// Ensure TLS for multi-cluster statefulset in each cluster
		mrsConfig := certs.MultiReplicaSetConfig(*mrs, clusterNum, item.ClusterName, replicasThisReconciliation)
		if status := certs.EnsureSSLCertsForStatefulSet(ctx, r.SecretClient, secretMemberClient, *mrs.Spec.Security, mrsConfig, log); !status.IsOK() {
			return status
		}

		certConfigurator := certs.MongoDBMultiX509CertConfigurator{
			MongoDBMultiCluster: mrs,
			ClusterNum:          clusterNum,
			Replicas:            replicasThisReconciliation,
			SecretReadClient:    r.SecretClient,
			SecretWriteClient:   secretMemberClient,
		}
		if status := r.ensureX509SecretAndCheckTLSType(ctx, certConfigurator, currentAgentAuthMode, log); !status.IsOK() {
			return status
		}

		// Copy the agent API key to the member cluster. Skip a no-op update so the member
		// Secret watch does not trigger another reconciliation for data that is already present.
		apiKeySecretName := mdb.AgentAPIKeySecretName(conn.GroupID())
		secretObject := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      apiKeySecretName,
				Namespace: mrs.Namespace,
				Labels:    mrs.GetOwnerLabels(),
			},
		}
		if err := syncAgentAPIKeySecret(ctx, r.client, memberClient, secretObject); err != nil {
			return workflow.Failed(err)
		}

		// get cert hash of tls secret if it exists
		certHash := enterprisepem.ReadHashFromSecret(ctx, r.SecretClient, mrs.Namespace, mrsConfig.CertSecretName, "", log)
		internalCertHash := enterprisepem.ReadHashFromSecret(ctx, r.SecretClient, mrs.Namespace, mrsConfig.InternalClusterSecretName, "", log)
		log.Debugf("Creating StatefulSet %s with %d replicas in cluster: %s", mrs.MultiStatefulsetName(clusterNum), replicasThisReconciliation, item.ClusterName)

		stsOverride := appsv1.StatefulSetSpec{}
		if item.StatefulSetConfiguration != nil {
			stsOverride = item.StatefulSetConfiguration.SpecWrapper.Spec
		}

		var automationAgentVersion string
		if architectures.IsRunningStaticArchitecture(mrs.Annotations, r.defaultArchitecture) {
			if !mrs.Spec.IsAgentImageOverridden() {
				automationAgentVersion, err = r.getAgentVersion(ctx, conn, conn.OpsManagerVersion().VersionString, false, log)
				if err != nil {
					log.Errorf("Impossible to get agent version, please override the agent image by providing a pod template")
					return workflow.Failed(xerrors.Errorf("Failed to get agent version: %w", err))
				}
			}
		}

		deleteSts, err := shouldDeleteStatefulSet(*mrs, lastAchieved, item)
		if err != nil {
			return workflow.Failed(xerrors.Errorf("failed to create StatefulSet in cluster: %s, err: %w", item.ClusterName, err))
		}

		podVars := newPodVars(conn, projectConfig, mrs.Spec.LogLevel)
		// The delete path only needs the StatefulSet name, so it skips the credential read.
		var credentialHash string
		if !deleteSts {
			credentialHash, err = create.AgentCredentialHash(ctx, secretMemberClient, mrs.Namespace, mconstruct.MultiClusterAgentSettingsSource(*mrs, &stsOverride), podVars.BaseURL, podVars.ProjectID)
			if err != nil {
				return create.AgentCredentialStatus(err, fmt.Sprintf("failed to prepare StatefulSet in cluster: %s", item.ClusterName))
			}
		}

		vaultInjectsAgentAPIKey := secretMemberClient.VaultClient != nil

		opts := mconstruct.MultiClusterReplicaSetOptions(
			mconstruct.WithClusterNum(clusterNum),
			Replicas(replicasThisReconciliation),
			mconstruct.WithStsOverride(&stsOverride),
			mconstruct.WithServiceName(mrs.MultiHeadlessServiceName(clusterNum)),
			PodEnvVars(podVars),
			WithVaultInjectedAgentAPIKey(vaultInjectsAgentAPIKey),
			WithAgentCredentialHash(credentialHash),
			CurrentAgentAuthMechanism(currentAgentAuthMode),
			CertificateHash(certHash),
			AgentCertHash(agentCertHash),
			WithAgentCertPath(agentCertPath),
			InternalClusterHash(internalCertHash),
			ManagedServerCABundleHash(managedServerCABundleHash),
			ManagedClientCABundleHash(managedClientCABundleHash),
			WithStsLabels(mrs.GetOwnerLabels()),
			WithAdditionalMongodConfig(mrs.Spec.GetAdditionalMongodConfig()),
			WithInitDatabaseNonStaticImage(images.ContainerImage(r.imageUrls, util.InitDatabaseImageUrlEnv, r.initDatabaseNonStaticImageVersion)),
			WithDatabaseNonStaticImage(images.ContainerImage(r.imageUrls, util.NonStaticDatabaseEnterpriseImage, r.databaseNonStaticImageVersion)),
			WithAgentImage(images.ContainerImage(r.imageUrls, util.AgentImageUrlEnv, automationAgentVersion)),
			WithCustomAgentURL(r.customAgentURL),

			WithMongodbImage(images.GetOfficialImage(r.imageUrls, mrs.Spec.Version, mrs.GetAnnotations(), r.defaultArchitecture, r.defaultImageType)),
			WithAgentDebug(r.agentDebug),
			WithAgentDebugImage(r.agentDebugImage),
			WithDefaultArchitecture(r.defaultArchitecture),
		)

		if deleteSts {
			sts := mconstruct.MultiClusterStatefulSet(*mrs, opts, log)
			if err := memberClient.Delete(ctx, &sts); err != nil && !apiErrors.IsNotFound(err) {
				return workflow.Failed(xerrors.Errorf("failed to delete StatefulSet in cluster: %s, err: %w", item.ClusterName, err))
			}
			continue
		}

		stsOptions := opts(*mrs)
		sts := mconstruct.MultiClusterStatefulSetFromOptions(*mrs, stsOptions, log)
		if err := create.ReconcileDatabaseAgentSettings(ctx, memberClient, secretMemberClient, sts, stsOptions); err != nil {
			return workflow.Failed(xerrors.Errorf("cannot render agent settings for cluster %s: %w", item.ClusterName, err))
		}
		mcNN := types.NamespacedName{Name: mrs.Name, Namespace: mrs.Namespace}
		if secretName := construct.MountedAgentAPIKeySecretName(sts); secretName != "" {
			r.resourceWatcher.RegisterWatchedMongodbResources(mcNN, construct.AgentSettingsConfigMapName(sts), secretName)
		}

		pvcResizeStatus := create.HandlePVCResize(ctx, memberClient, &sts, log)
		if !pvcResizeStatus.IsOK() {
			return pvcResizeStatus
		}

		if err := r.updateStatusFromInnerMethod(ctx, mrs, log, pvcResizeStatus); err != nil {
			return workflow.Failed(xerrors.Errorf("%w", err))
		}

		mutatedSts, err := statefulset.CreateOrUpdateStatefulset(ctx, memberClient, mrs.Namespace, log, &sts)
		if err != nil {
			return workflow.Failed(xerrors.Errorf("failed to create/update StatefulSet in cluster: %s, err: %w", item.ClusterName, err))
		}

		expectedGeneration := mutatedSts.GetGeneration()
		statefulsetStatus := statefulset.GetStatefulSetStatus(ctx, sts.Namespace, sts.Name, expectedGeneration, memberClient)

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

	log.Infof("Successfully ensured all StatefulSets are ready")
	return workflow.OK()
}

// updateStatusFromInnerMethod ensures to only update the status if it has been updated.
// Since spec.Mapping is just a cache, it would be replaced; therefore, we need to cache it
func (r *ReconcileMongoDbMultiReplicaSet) updateStatusFromInnerMethod(ctx context.Context, mrs *mdbmultiv1.MongoDBMultiCluster, log *zap.SugaredLogger, workflowStatus workflow.Status) error {
	// if there are no pvc changes, then we don't need to update the status
	if !workflow.ContainsPVCOption(workflowStatus.StatusOptions()) {
		return nil
	}
	tmpMapping := mrs.Spec.Mapping
	_, err := r.updateStatus(ctx, mrs, workflow.Pending(""), log, workflowStatus.StatusOptions()...)
	mrs.Spec.Mapping = tmpMapping
	if err != nil {
		return err
	}
	return nil
}

// shouldDeleteStatefulSet returns a boolean value indicating whether the StatefulSet associated with
// the given cluster spec item should be deleted or not.
func shouldDeleteStatefulSet(mrs mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec, item mdb.ClusterSpecItem) (bool, error) {
	for _, specItem := range mrs.Spec.ClusterSpecList {
		if item.ClusterName == specItem.ClusterName {
			// this spec value has been explicitly defined, don't delete it.
			return false, nil
		}
	}

	items, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return false, err
	}

	for _, specItem := range items {
		if item.ClusterName == specItem.ClusterName {
			// we delete only if we have fully scaled down and are at 0 members
			return specItem.Members == 0, nil
		}
	}

	// we are in the process of scaling down to 0, and should not yet delete the statefulset
	return false, nil
}

// getMembersForClusterSpecItemThisReconciliation returns the value members should have for a given cluster spec item
// for a given reconciliation. This value should increment or decrement in one cluster by one member each reconciliation
// when a scaling operation is taking place.
func getMembersForClusterSpecItemThisReconciliation(mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec, item mdb.ClusterSpecItem) (int, error) {
	clusterSpecList, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return -1, err
	}
	for _, clusterItem := range clusterSpecList {
		if clusterItem.ClusterName == item.ClusterName {
			return clusterItem.Members, nil
		}
	}
	return -1, xerrors.Errorf("did not find %s in cluster spec list", item.ClusterName)
}

// MultiReplicaSetDeploymentState is the operator-owned state of a MongoDBMultiCluster, kept in the <name>-mdbmc-state ConfigMap.
type MultiReplicaSetDeploymentState struct {
	CommonDeploymentState   `json:",inline"`
	LastAchievedSpec        *mdbmultiv1.MongoDBMultiSpec `json:"lastAchievedSpec"`
	LastAchievedRsMemberIds map[string]int               `json:"lastAchievedRsMemberIds"` // processName -> member id, of this replica set only
	LastConfiguredRoles     []string                     `json:"lastConfiguredRoles"`
	LastAppliedFCV          string                       `json:"lastAppliedFCV,omitempty"`
}

func NewMultiReplicaSetDeploymentState() *MultiReplicaSetDeploymentState {
	return &MultiReplicaSetDeploymentState{
		CommonDeploymentState:   CommonDeploymentState{ClusterMapping: map[string]int{}},
		LastAchievedRsMemberIds: map[string]int{},
		LastConfiguredRoles:     []string{},
	}
}

// multiReplicaSetStateNameSuffix keeps the ConfigMap name apart from <name>-state: an external AppDB MongoDBMultiCluster
// is named <om>-db, the name of the internal AppDB whose state lives in <om>-db-state.
const multiReplicaSetStateNameSuffix = "mdbmc-state"

func newMultiReplicaSetStateStore(mrs *mdbmultiv1.MongoDBMultiCluster, c kubernetesClient.Client) *StateStore[MultiReplicaSetDeploymentState] {
	return NewStateStoreWithNameSuffix[MultiReplicaSetDeploymentState](mrs, kube.BaseOwnerReference(mrs), c, multiReplicaSetStateNameSuffix)
}

// multiReplicaSetReconcileState is the deployment state of a single reconcile execution.
// The reconciler is shared between concurrent reconciles, so it cannot hold it.
type multiReplicaSetReconcileState struct {
	store      *StateStore[MultiReplicaSetDeploymentState]
	deployment *MultiReplicaSetDeploymentState
}

// initializeMultiReplicaSetStateStore reads the deployment state, migrating it from the legacy annotations when the
// state ConfigMap is missing (a fresh deployment migrates to an empty state), and hydrates mrs.Spec.Mapping.
// Cluster indexes are assigned and persisted up front, as they name resources created before the reconcile succeeds.
// A read-only initialization never writes, deletion uses it as writing in a terminating namespace fails.
func initializeMultiReplicaSetStateStore(ctx context.Context, c kubernetesClient.Client, mrs *mdbmultiv1.MongoDBMultiCluster, readOnly bool, log *zap.SugaredLogger) (*multiReplicaSetReconcileState, error) {
	store := newMultiReplicaSetStateStore(mrs, c)
	state, needsWrite, err := loadMultiReplicaSetDeploymentState(ctx, c, store, mrs, log)
	if err != nil {
		return nil, err
	}

	clusterMapping := multicluster.AssignIndexesForMemberClusterNames(state.ClusterMapping, memberClusterNamesForIndexes(mrs, state.LastAchievedSpec))
	if len(clusterMapping) != len(state.ClusterMapping) {
		needsWrite = true
	}
	state.ClusterMapping = clusterMapping

	if needsWrite && !readOnly {
		if err := store.WriteState(ctx, state, log); err != nil {
			return nil, err
		}
	}

	mrs.Spec.Mapping = state.ClusterMapping
	return &multiReplicaSetReconcileState{store: store, deployment: state}, nil
}

// ReadMultiReplicaSetClusterMapping returns the cluster index mapping of a MongoDBMultiCluster for readers that
// derive hostnames from it. It reads the state ConfigMap, falls back to the legacy annotation, and never writes.
func ReadMultiReplicaSetClusterMapping(ctx context.Context, c kubernetesClient.Client, mrs *mdbmultiv1.MongoDBMultiCluster) (map[string]int, error) {
	store := newMultiReplicaSetStateStore(mrs, c)
	state, _, err := loadMultiReplicaSetDeploymentState(ctx, c, store, mrs, zap.S())
	if err != nil {
		return nil, err
	}
	return state.ClusterMapping, nil
}

// memberClusterNamesForIndexes returns, in desired-spec order, the clusters that need an index.
func memberClusterNamesForIndexes(mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec) []string {
	names := make([]string, 0)
	for _, item := range mrs.GetDesiredSpecList() {
		names = append(names, item.ClusterName)
	}
	for _, item := range mrs.Spec.ClusterSpecList {
		names = append(names, item.ClusterName)
	}
	if lastAchieved != nil {
		for _, item := range lastAchieved.GetClusterSpecList() {
			names = append(names, item.ClusterName)
		}
	}
	return names
}

// loadMultiReplicaSetDeploymentState returns the persisted state without writing it. needsWrite is true when
// the returned state differs from what the ConfigMap holds.
func loadMultiReplicaSetDeploymentState(ctx context.Context, c kubernetesClient.Client, store *StateStore[MultiReplicaSetDeploymentState], mrs *mdbmultiv1.MongoDBMultiCluster, log *zap.SugaredLogger) (*MultiReplicaSetDeploymentState, bool, error) {
	if err := verifyMultiReplicaSetStateOwner(ctx, c, mrs); err != nil {
		return nil, false, err
	}

	state, err := store.ReadState(ctx)
	if err != nil {
		if !apiErrors.IsNotFound(err) {
			return nil, false, err
		}
		// A fresh deployment, the first reconcile after an operator upgrade and a deleted state ConfigMap look the same:
		// the state is rebuilt from the legacy annotations, which are kept up to date for downgrade.
		log.Infof("Migrating deployment state from annotations to the configmap based deployment state")
		migrated, err := migrateToNewDeploymentState(mrs)
		return migrated, true, err
	}
	if state.ClusterMapping == nil {
		state.ClusterMapping = map[string]int{}
	}
	if state.LastAchievedRsMemberIds == nil {
		state.LastAchievedRsMemberIds = map[string]int{}
	}

	adopted, err := adoptAnnotationStateIfNewer(mrs, state)
	if err != nil {
		return nil, false, err
	}
	return state, adopted, nil
}

// verifyMultiReplicaSetStateOwner fails when a <name>-mdbmc-state ConfigMap exists but belongs to another resource.
func verifyMultiReplicaSetStateOwner(ctx context.Context, c kubernetesClient.Client, mrs *mdbmultiv1.MongoDBMultiCluster) error {
	cmName := fmt.Sprintf("%s-%s", mrs.Name, multiReplicaSetStateNameSuffix)
	cm, err := c.GetConfigMap(ctx, kube.ObjectKey(mrs.Namespace, cmName))
	if err != nil {
		if apiErrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if expected := mrs.GetOwnerLabels()[mdbmultiv1.LabelResourceOwner]; cm.Labels[mdbmultiv1.LabelResourceOwner] != expected {
		return xerrors.Errorf("ConfigMap %s/%s already exists and is not owned by the MongoDBMultiCluster %s (expected label %s=%s)", mrs.Namespace, cmName, mrs.Name, mdbmultiv1.LabelResourceOwner, expected)
	}
	return nil
}

// migrateToNewDeploymentState builds the state from the legacy annotations and the status.
func migrateToNewDeploymentState(mrs *mdbmultiv1.MongoDBMultiCluster) (*MultiReplicaSetDeploymentState, error) {
	state := NewMultiReplicaSetDeploymentState()

	lastAchievedSpec, err := mrs.ReadLastAchievedSpec()
	if err != nil {
		return nil, err
	}
	state.LastAchievedSpec = lastAchievedSpec

	if mappingStr, ok := mrs.Annotations[mdbmultiv1.LastClusterNumMapping]; ok {
		if err := json.Unmarshal([]byte(mappingStr), &state.ClusterMapping); err != nil {
			return nil, xerrors.Errorf("failed to read the %s annotation: %w", mdbmultiv1.LastClusterNumMapping, err)
		}
		if state.ClusterMapping == nil {
			state.ClusterMapping = map[string]int{}
		}
	}

	memberIds, err := getReplicaSetProcessIdsFromAnnotation(*mrs)
	if err != nil {
		return nil, err
	}
	if memberIds != nil {
		state.LastAchievedRsMemberIds = memberIds
	}

	roles, err := getPreviousRolesFromAnnotation(*mrs)
	if err != nil {
		return nil, err
	}
	if roles != nil {
		state.LastConfiguredRoles = roles
	}

	state.LastAppliedFCV = mrs.Status.FeatureCompatibilityVersion
	return state, nil
}

// adoptAnnotationStateIfNewer handles an older operator that advanced the legacy annotations after a downgrade,
// leaving the state ConfigMap stale. As the annotations are written before the ConfigMap, a lastAchievedSpec annotation
// that differs from the state can only come from someone else, so the state is rebuilt from the annotations.
// An absent annotation means the ConfigMap is trusted.
func adoptAnnotationStateIfNewer(mrs *mdbmultiv1.MongoDBMultiCluster, state *MultiReplicaSetDeploymentState) (bool, error) {
	annotationSpec, err := mrs.ReadLastAchievedSpec()
	if err != nil {
		return false, err
	}
	if annotationSpec == nil {
		return false, nil
	}

	// Compared after a round trip through the type, to ignore serialization differences (nil vs empty, field order).
	annotationSpecBytes, err := json.Marshal(annotationSpec)
	if err != nil {
		return false, err
	}
	stateSpecBytes, err := json.Marshal(state.LastAchievedSpec)
	if err != nil {
		return false, err
	}
	if bytes.Equal(annotationSpecBytes, stateSpecBytes) {
		return false, nil
	}

	migrated, err := migrateToNewDeploymentState(mrs)
	if err != nil {
		return false, err
	}

	// Annotation entries win. An entry only in the ConfigMap (reserved by a reconcile that did not succeed) is kept
	// unless the annotation mapping already uses its index.
	mergedMapping := maps.Clone(migrated.ClusterMapping)
	usedIndexes := map[int]bool{}
	for _, index := range mergedMapping {
		usedIndexes[index] = true
	}
	for clusterName, index := range state.ClusterMapping {
		if _, ok := mergedMapping[clusterName]; !ok && !usedIndexes[index] {
			mergedMapping[clusterName] = index
			usedIndexes[index] = true
		}
	}

	state.LastAchievedSpec = migrated.LastAchievedSpec
	state.ClusterMapping = mergedMapping
	state.LastAchievedRsMemberIds = migrated.LastAchievedRsMemberIds
	state.LastConfiguredRoles = migrated.LastConfiguredRoles
	// Adoption means an older operator was in charge, so its status is fresher than the state.
	if migrated.LastAppliedFCV != "" {
		state.LastAppliedFCV = migrated.LastAppliedFCV
	}
	return true, nil
}

// saveLastAchievedSpec persists the state this reconcile achieved. The legacy annotations are written first
// and kept for downgrade: if the state ConfigMap write fails, the annotations are ahead and the next
// reconcile adopts them (see adoptAnnotationStateIfNewer).
func (r *ReconcileMongoDbMultiReplicaSet) saveLastAchievedSpec(ctx context.Context, mrs mdbmultiv1.MongoDBMultiCluster, reconcileState *multiReplicaSetReconcileState, achievedSpecList mdb.ClusterSpecList, rsMemberIds map[string]map[string]int, log *zap.SugaredLogger) error {
	lastAchievedSpec := mrs.Spec
	lastAchievedSpec.ClusterSpecList = achievedSpecList
	achievedSpecBytes, err := json.Marshal(lastAchievedSpec)
	if err != nil {
		return err
	}

	if mrs.Annotations == nil {
		mrs.Annotations = map[string]string{}
	}

	// TODO Find a way to avoid using the spec for this field as we're not writing the information
	// back in the resource and the user does not set it.
	clusterNumBytes, err := json.Marshal(mrs.Spec.Mapping)
	if err != nil {
		return err
	}
	annotationsToAdd := make(map[string]string)

	annotationsToAdd[util.LastAchievedSpec] = string(achievedSpecBytes)
	if string(clusterNumBytes) != "null" {
		annotationsToAdd[mdbmultiv1.LastClusterNumMapping] = string(clusterNumBytes)
	}

	if len(rsMemberIds) > 0 {
		rsMemberIdsBytes, err := json.Marshal(rsMemberIds)
		if err != nil {
			return err
		}
		if len(rsMemberIdsBytes) > 0 {
			annotationsToAdd[util.LastAchievedRsMemberIds] = string(rsMemberIdsBytes)
		}
	}

	// Set annotation and state for previously configured roles
	roleAnnotation, roles, err := r.getRoleAnnotation(ctx, mrs.Spec.DbCommonSpec, r.enableClusterMongoDBRoles, kube.ObjectKeyFromApiObject(&mrs))
	if err != nil {
		return err
	}
	maps.Copy(annotationsToAdd, roleAnnotation)

	if err := annotations.SetAnnotations(ctx, &mrs, annotationsToAdd, r.client); err != nil {
		return err
	}

	state := reconcileState.deployment
	state.LastAchievedSpec = &lastAchievedSpec
	state.ClusterMapping = mrs.Spec.Mapping
	state.LastAchievedRsMemberIds = rsMemberIds[mrs.Name]
	if state.LastAchievedRsMemberIds == nil {
		state.LastAchievedRsMemberIds = map[string]int{}
	}
	state.LastConfiguredRoles = roles
	state.LastAppliedFCV = mrs.Status.FeatureCompatibilityVersion
	return reconcileState.store.WriteState(ctx, state, log)
}

// updateOmDeploymentRs performs OM registration operation for the replicaset. So the changes will be finally propagated
// to automation agents in containers
func (r *ReconcileMongoDbMultiReplicaSet) updateOmDeploymentRs(ctx context.Context, conn om.Connection, mrs *mdbmultiv1.MongoDBMultiCluster, state *MultiReplicaSetDeploymentState, agentCertPath, tlsCertPath, internalClusterCertPath string, isRecovering bool, waitForReadyState bool, skipAgentWaits bool, log *zap.SugaredLogger) error {
	reachableHostnames := make([]string, 0)

	clusterSpecList, err := mrs.GetClusterSpecItems(state.LastAchievedSpec)
	if err != nil {
		return err
	}
	failedClusterNames, err := mrs.GetFailedClusterNames()
	if err != nil {
		// When failing to retrieve the list of failed clusters we proceed assuming there are no failed clusters,
		// but log the error as it indicates a malformed annotation.
		log.Errorf("failed retrieving list of failed clusters: %s", err.Error())
	}
	for _, spec := range clusterSpecList {
		hostnamesToAdd := dns.GetMultiClusterProcessHostnames(mrs.Name, mrs.Namespace, mrs.ClusterNum(spec.ClusterName), spec.Members, mrs.Spec.GetClusterDomain(), mrs.Spec.GetExternalDomainForMemberCluster(spec.ClusterName))
		if stringutil.Contains(failedClusterNames, spec.ClusterName) {
			log.Debugf("Skipping hostnames %+v as they are part of the failed cluster %s ", hostnamesToAdd, spec.ClusterName)
			continue
		}
		if mrs.GetClusterSpecByName(spec.ClusterName) == nil {
			log.Debugf("Skipping hostnames %+v as they are part of a cluster not known by the operator %s ", hostnamesToAdd, spec.ClusterName)
			continue
		}
		reachableHostnames = append(reachableHostnames, hostnamesToAdd...)
	}

	if waitForReadyState {
		err = agents.WaitForRsAgentsToRegisterSpecifiedHostnames(ctx, conn, reachableHostnames, log)
		if err != nil && !isRecovering {
			return err
		}
	}

	existingDeployment, err := conn.ReadDeployment(ctx)
	if err != nil {
		return err
	}

	processIds := getReplicaSetProcessIdsFromReplicaSets(mrs.GetName(), existingDeployment)

	// If there is no replicaset configuration saved in OM, it might be a new project, so we check the ids saved in the deployment state
	// A project migration can happen if .spec.opsManager.configMapRef is changed, or the original configMap has been modified.
	if len(processIds) == 0 {
		processIds = maps.Clone(state.LastAchievedRsMemberIds)
	}
	log.Debugf("Existing process Ids: %+v", processIds)

	processes, err := process.CreateMongodProcessesWithLimitMulti(r.imageUrls[util.MongodbImageEnv], r.forceEnterprise, *mrs, clusterSpecList, mrs.CalculateFeatureCompatibilityVersion(state.LastAppliedFCV), tlsCertPath, r.defaultArchitecture, true)
	if err != nil && !isRecovering {
		return err
	}

	if len(processes) != len(mrs.Spec.GetMemberOptions()) {
		log.Warnf("the number of member options is different than the number of mongod processes to be created: %d processes - %d replica set member options", len(processes), len(mrs.Spec.GetMemberOptions()))
	}
	rs := om.NewMultiClusterReplicaSetWithProcesses(om.NewReplicaSet(mrs.GetName(), mrs.Spec.Version), processes, mrs.Spec.GetMemberOptions(), processIds, mrs.Spec.Connectivity)

	caFilePath, clusterCAFilePath, err := databaseCAFilePaths(ctx, r.client, mrs.GetSecurity(), mrs.Name, mrs.Namespace)
	if err != nil {
		return err
	}

	// Inside the authentication update, skipAgentWaits works like isRecovering: agents that don't reach
	// goal state don't fail it, and the clusterFile path is always written, which here is the legacy path
	// anyway. Unlike isRecovering, errors still fail the reconcile.
	status, additionalReconciliationRequired := r.updateOmAuthentication(ctx, conn, rs.GetProcessNames(), mrs, agentCertPath, caFilePath, internalClusterCertPath, mrs.Spec.GetDownloadBase(), isRecovering || skipAgentWaits, log)
	if !status.IsOK() && !isRecovering {
		return xerrors.Errorf("failed to enable Authentication for MongoDB Multi Replicaset")
	}

	lastMongodbConfig := mrs.GetLastAdditionalMongodConfig(state.LastAchievedSpec)

	err = conn.ReadUpdateDeployment(ctx,
		func(d om.Deployment) error {
			return ReconcileReplicaSetAC(ctx, d, mrs.Spec.DbCommonSpec, lastMongodbConfig, mrs.GetName(), rs, nil, caFilePath, clusterCAFilePath, internalClusterCertPath, nil, log)
		},
		log)

	if err != nil && !isRecovering {
		return err
	}

	if mrs.IsRoleAppDB() {
		if err := r.ensureAppDBRoleUser(ctx, mrs, conn); err != nil {
			return err
		}
		if err := r.ensureAppDBRoleKeyfile(ctx, mrs, conn); err != nil {
			return err
		}
	}

	reconcileResult, err := ReconcileLogRotateSetting(ctx, conn, mrs.Spec.Agent, log)
	if !reconcileResult.IsOK() {
		return xerrors.Errorf("failed to configure logrotation for MongoDBMultiCluster RS, err: %w", err)
	}

	if additionalReconciliationRequired {
		return xerrors.Errorf("failed to complete reconciliation")
	}

	status = r.ensureBackupConfigurationAndUpdateStatus(ctx, conn, mrs, r.SecretClient, log, 0)
	if !status.IsOK() && !isRecovering {
		return xerrors.Errorf("failed to configure backup for MongoDBMultiCluster RS: %s", workflowStatusMessage(status))
	}

	reachableProcessNames := make([]string, 0)
	for _, proc := range rs.Processes {
		if stringutil.Contains(reachableHostnames, proc.HostName()) {
			reachableProcessNames = append(reachableProcessNames, proc.Name())
		}
	}
	if waitForReadyState {
		if err := om.WaitForReadyState(ctx, conn, reachableProcessNames, isRecovering, log); err != nil && !isRecovering {
			return err
		}
	}
	return nil
}

// workflowStatusMessage returns the message of the workflow status, e.g. the error returned by Ops Manager.
func workflowStatusMessage(s workflow.Status) string {
	if option, exists := mdbstatus.GetOption(s.StatusOptions(), mdbstatus.MessageOption{}); exists {
		return option.(mdbstatus.MessageOption).Message
	}
	return ""
}

func getReplicaSetProcessIdsFromAnnotation(mrs mdbmultiv1.MongoDBMultiCluster) (map[string]int, error) {
	if processIdsStr, ok := mrs.Annotations[util.LastAchievedRsMemberIds]; ok {
		processIds := make(map[string]map[string]int)
		if err := json.Unmarshal([]byte(processIdsStr), &processIds); err != nil {
			return map[string]int{}, err
		}
		return processIds[mrs.Name], nil
	}
	return make(map[string]int), nil
}

func getPreviousRolesFromAnnotation(mrs mdbmultiv1.MongoDBMultiCluster) ([]string, error) {
	if rolesString, ok := mrs.Annotations[util.LastConfiguredRoles]; ok {
		var roles []string
		if err := json.Unmarshal([]byte(rolesString), &roles); err != nil {
			return nil, err
		}
		return roles, nil
	}
	return nil, nil
}

func getSRVService(mrs *mdbmultiv1.MongoDBMultiCluster) corev1.Service {
	additionalConfig := mrs.Spec.GetAdditionalMongodConfig()
	port := additionalConfig.GetPortOrDefault()

	svc := service.Builder().
		SetName(fmt.Sprintf("%s-svc", mrs.Name)).
		SetNamespace(mrs.Namespace).
		SetSelector(mconstruct.PodLabel(mrs.Name)).
		SetLabels(mrs.GetOwnerLabels()).
		SetPublishNotReadyAddresses(true).
		AddPort(&corev1.ServicePort{Port: port, Name: "mongodb"}).
		AddPort(&corev1.ServicePort{Port: create.GetNonEphemeralBackupPort(port), Name: "backup", TargetPort: intstr.IntOrString{IntVal: create.GetNonEphemeralBackupPort(port)}}).
		Build()

	return svc
}

func getExternalService(mrs *mdbmultiv1.MongoDBMultiCluster, clusterName string, podNum int) corev1.Service {
	clusterNum := mrs.ClusterNum(clusterName)

	svc := getService(mrs, clusterName, podNum)
	svc.Name = dns.GetMultiExternalServiceName(mrs.GetName(), clusterNum, podNum)
	svc.Spec.Type = corev1.ServiceTypeLoadBalancer

	externalAccessConfig := mrs.Spec.GetExternalAccessConfigurationForMemberCluster(clusterName)
	if externalAccessConfig != nil {
		// first we override with the Service spec from the root and then from a specific cluster.
		if mrs.Spec.ExternalAccessConfiguration != nil {
			globalOverrideSpecWrapper := mrs.Spec.ExternalAccessConfiguration.ExternalService.SpecWrapper
			if globalOverrideSpecWrapper != nil {
				svc.Spec = merge.ServiceSpec(svc.Spec, globalOverrideSpecWrapper.Spec)
			}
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

func getService(mrs *mdbmultiv1.MongoDBMultiCluster, clusterName string, podNum int) corev1.Service {
	svcLabels := map[string]string{
		appsv1.StatefulSetPodNameLabel: dns.GetMultiPodName(mrs.Name, mrs.ClusterNum(clusterName), podNum),
	}
	svcLabels = merge.StringToStringMap(svcLabels, mrs.GetOwnerLabels())

	labelSelectors := map[string]string{
		appsv1.StatefulSetPodNameLabel: dns.GetMultiPodName(mrs.Name, mrs.ClusterNum(clusterName), podNum),
		util.OperatorLabelName:         util.OperatorLabelValue,
	}

	additionalConfig := mrs.Spec.GetAdditionalMongodConfig()
	port := additionalConfig.GetPortOrDefault()

	svc := service.Builder().
		SetName(dns.GetMultiServiceName(mrs.Name, mrs.ClusterNum(clusterName), podNum)).
		SetNamespace(mrs.Namespace).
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

// reconcileServices makes sure that we have a service object corresponding to each statefulset pod
// in the member clusters
func (r *ReconcileMongoDbMultiReplicaSet) reconcileServices(ctx context.Context, log *zap.SugaredLogger, mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec) error {
	clusterSpecList, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return err
	}
	failedClusterNames, err := mrs.GetFailedClusterNames()
	if err != nil {
		log.Errorf("failed retrieving list of failed clusters: %s", err.Error())
	}

	for _, e := range clusterSpecList {
		if stringutil.Contains(failedClusterNames, e.ClusterName) {
			log.Warnf(fmt.Sprintf("cluster %s is marked as failed", e.ClusterName))
			continue
		}

		client, ok := r.memberClusterClientsMap[e.ClusterName]
		if !ok {
			log.Warnf(fmt.Sprintf("cluster %s missing from client map", e.ClusterName))
			continue
		}
		if e.Members == 0 {
			log.Warnf("skipping services creation: no members assigned to cluster %s", e.ClusterName)
			continue
		}

		// ensure SRV service
		srvService := getSRVService(mrs)
		if err := ensureSRVService(ctx, client, srvService, e.ClusterName); err != nil {
			return err
		}
		log.Infof("Successfully created SRV service %s in cluster %s", srvService.Name, e.ClusterName)

		// ensure Headless service
		headlessServiceName := mrs.MultiHeadlessServiceName(mrs.ClusterNum(e.ClusterName))
		nameSpacedName := kube.ObjectKey(mrs.Namespace, headlessServiceName)
		headlessService := create.BuildService(nameSpacedName, mrs, new(headlessServiceName), nil, mrs.Spec.AdditionalMongodConfig.GetPortOrDefault(), omv1.MongoDBOpsManagerServiceDefinition{Type: corev1.ServiceTypeClusterIP})
		headlessService.OwnerReferences = nil
		if err := ensureHeadlessService(ctx, client, headlessService, e.ClusterName); err != nil {
			return err
		}
		log.Infof("Successfully created headless service %s in cluster: %s", headlessServiceName, e.ClusterName)
	}

	// by default, we would create the duplicate services
	shouldCreateDuplicates := mrs.Spec.DuplicateServiceObjects == nil || *mrs.Spec.DuplicateServiceObjects
	for memberClusterName, memberClusterClient := range r.memberClusterClientsMap {
		if stringutil.Contains(failedClusterNames, memberClusterName) {
			log.Warnf(fmt.Sprintf("cluster %s is marked as failed, skipping creation of services", memberClusterName))
			continue
		}

		for _, clusterSpecItem := range clusterSpecList {
			if !shouldCreateDuplicates && clusterSpecItem.ClusterName != memberClusterName {
				// skip creating of other cluster's services (duplicates) in the current cluster
				continue
			}

			if err := ensureServices(ctx, memberClusterClient, memberClusterName, mrs, clusterSpecItem, log); err != nil {
				return err
			}
		}
	}

	return nil
}

func ensureSRVService(ctx context.Context, client service.GetUpdateCreator, svc corev1.Service, clusterName string) error {
	err := service.CreateOrUpdateService(ctx, client, svc)
	if err != nil && !apiErrors.IsAlreadyExists(err) {
		return xerrors.Errorf("failed to create SRV service: % in cluster: %s, err: %w", svc.Name, clusterName, err)
	}
	return nil
}

// ensureServices creates pod services and/or external services.
// If externalAccess is defined (at spec or clusterSpecItem level) then we always create an external service.
// If externalDomain is defined then we DO NOT create pod services (service created for each pod selecting only 1 pod).
// When there are external domains used, we don't use internal pod-service FQDNs as hostnames at all,
// so there is no point in creating pod services.
// But when external domains are not used, then mongod process hostnames use pod service FQDN, and
// at the same time user might want to expose externally using external services.
func ensureServices(ctx context.Context, client service.GetUpdateCreator, clientClusterName string, m *mdbmultiv1.MongoDBMultiCluster, clusterSpecItem mdb.ClusterSpecItem, log *zap.SugaredLogger) error {
	for podNum := 0; podNum < clusterSpecItem.Members; podNum++ {
		var svc corev1.Service
		if m.Spec.GetExternalAccessConfigurationForMemberCluster(clusterSpecItem.ClusterName) != nil {
			svc = getExternalService(m, clusterSpecItem.ClusterName, podNum)
			externalDomain := m.Spec.GetExternalDomainForMemberCluster(clusterSpecItem.ClusterName)
			placeholderReplacer := create.GetMultiClusterMongoDBPlaceholderReplacer(m.Name, m.Name, m.Namespace, clusterSpecItem.ClusterName, m.ClusterNum(clusterSpecItem.ClusterName), externalDomain, m.Spec.ClusterDomain, podNum)
			if processedAnnotations, replacedFlag, err := placeholderReplacer.ProcessMap(svc.Annotations); err != nil {
				return xerrors.Errorf("failed to process annotations in external service %s in cluster %s: %w", svc.Name, clientClusterName, err)
			} else if replacedFlag {
				log.Debugf("Replaced placeholders in annotations in external service %s in cluster: %s. Annotations before: %+v, annotations after: %+v", svc.Name, clientClusterName, svc.Annotations, processedAnnotations)
				svc.Annotations = processedAnnotations
			}

			err := service.CreateOrUpdateService(ctx, client, svc)
			if err != nil && !apiErrors.IsAlreadyExists(err) {
				return xerrors.Errorf("failed to create external service %s in cluster: %s, err: %w", svc.Name, clientClusterName, err)
			}
		}

		// we create regular pod-services only if we don't use external domains
		if m.Spec.GetExternalDomainForMemberCluster(clusterSpecItem.ClusterName) == nil {
			svc = getService(m, clusterSpecItem.ClusterName, podNum)
			err := service.CreateOrUpdateService(ctx, client, svc)
			if err != nil && !apiErrors.IsAlreadyExists(err) {
				return xerrors.Errorf("failed to create pod service %s in cluster: %s, err: %w", svc.Name, clientClusterName, err)
			}
		}
	}
	return nil
}

// syncAgentAPIKeySecret copies the central agent key Secret to the member cluster when the data
// differs. The member cluster Secret watch must not observe a no-op update on every reconcile.
func syncAgentAPIKeySecret(ctx context.Context, centralClient, memberClient kubernetesClient.Client, target corev1.Secret) error {
	data, err := secret.ReadByteData(ctx, centralClient, kube.ObjectKey(target.Namespace, target.Name))
	if err != nil {
		return err
	}
	target.Data = data
	if err := secret.CreateOrUpdateIfNeeded(ctx, memberClient, target); err != nil {
		if apiErrors.IsNotFound(err) {
			return secret.CreateOrUpdate(ctx, memberClient, target)
		}
		return err
	}
	return nil
}

func ensureHeadlessService(ctx context.Context, client service.GetUpdateCreator, svc corev1.Service, clusterName string) error {
	err := service.CreateOrUpdateService(ctx, client, svc)
	if err != nil && !apiErrors.IsAlreadyExists(err) {
		return xerrors.Errorf("failed to create headless service: %s in cluster: %s, err: %w", svc.Name, clusterName, err)
	}
	return nil
}

func getHostnameOverrideConfigMap(mrs mdbmultiv1.MongoDBMultiCluster, clusterNum int, clusterName string, members int) corev1.ConfigMap {
	data := make(map[string]string)

	externalDomain := mrs.Spec.GetExternalDomainForMemberCluster(clusterName)
	for podNum := range members {
		key := dns.GetMultiPodName(mrs.Name, clusterNum, podNum)
		data[key] = dns.GetMultiClusterPodServiceFQDN(mrs.Name, mrs.Namespace, clusterNum, externalDomain, podNum, mrs.Spec.GetClusterDomain())
	}

	cm := corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-hostname-override", mrs.Name),
			Namespace: mrs.Namespace,
			Labels:    mrs.GetOwnerLabels(),
		},
		Data: data,
	}
	return cm
}

func (r *ReconcileMongoDbMultiReplicaSet) reconcileHostnameOverrideConfigMap(ctx context.Context, log *zap.SugaredLogger, mrs mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec) error {
	clusterSpecList, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return err
	}
	failedClusterNames, err := mrs.GetFailedClusterNames()
	if err != nil {
		log.Warnf("failed retrieving list of failed clusters: %s", err.Error())
	}

	for _, e := range clusterSpecList {
		if stringutil.Contains(failedClusterNames, e.ClusterName) {
			log.Warnf(fmt.Sprintf("failed to create configmap: cluster %s is marked as failed", e.ClusterName))
			continue
		}

		client, ok := r.memberClusterClientsMap[e.ClusterName]
		if !ok {
			log.Warnf(fmt.Sprintf("failed to create configmap: cluster %s is missing from client map", e.ClusterName))
			continue
		}
		cm := getHostnameOverrideConfigMap(mrs, mrs.ClusterNum(e.ClusterName), e.ClusterName, e.Members)

		err = configmap.CreateOrUpdate(ctx, client, cm)
		if err != nil && !apiErrors.IsAlreadyExists(err) {
			return xerrors.Errorf("failed to create configmap: %s in cluster: %s, err: %w", cm.Name, e.ClusterName, err)
		}
		log.Infof("Successfully ensured configmap: %s in cluster: %s", cm.Name, e.ClusterName)

	}
	return nil
}

func (r *ReconcileMongoDbMultiReplicaSet) reconcileOMCAConfigMap(ctx context.Context, log *zap.SugaredLogger, mrs mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec, configMapName string) error {
	clusterSpecList, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return err
	}
	failedClusterNames, err := mrs.GetFailedClusterNames()
	if err != nil {
		log.Warnf("failed retrieving list of failed clusters: %s", err.Error())
	}

	cm, err := r.client.GetConfigMap(ctx, kube.ObjectKey(mrs.Namespace, configMapName))
	if err != nil {
		return err
	}
	for _, clusterSpecItem := range clusterSpecList {
		if stringutil.Contains(failedClusterNames, clusterSpecItem.ClusterName) {
			log.Warnf("failed to create configmap %s: cluster %s is marked as failed", configMapName, clusterSpecItem.ClusterName)
			continue
		}
		client := r.memberClusterClientsMap[clusterSpecItem.ClusterName]
		memberCm := configmap.Builder().SetName(configMapName).SetNamespace(mrs.Namespace).SetData(cm.Data).Build()
		err := configmap.CreateOrUpdate(ctx, client, memberCm)
		if err != nil && !apiErrors.IsAlreadyExists(err) {
			return xerrors.Errorf("failed to create configmap: %s in cluster %s, err: %w", cm.Name, clusterSpecItem.ClusterName, err)
		}
		log.Infof("Sucessfully ensured configmap: %s in cluster: %s", cm.Name, clusterSpecItem.ClusterName)
	}
	return nil
}

// AddMultiReplicaSetController creates a new MongoDbMultiReplicaset Controller and adds it to the Manager. The Manager will set fields on the Controller
// and Start it when the Manager is Started.
func AddMultiReplicaSetController(
	ctx context.Context,
	mgr manager.Manager,
	imageUrls images.ImageUrls,
	initDatabaseNonStaticImageVersion,
	databaseNonStaticImageVersion string,
	forceEnterprise,
	enableClusterMongoDBRoles,
	agentDebug bool,
	agentDebugImage string,
	defaultArchitecture architectures.DefaultArchitecture,
	defaultImageType architectures.ImageType,
	requiredHealthyStreak int,
	memberClustersMap map[string]cluster.Cluster,
	omMetrics OMMetricsMultiplexer,
	allowedIssuers certs.AllowedIssuers,
) error {
	// The operator decides once, at startup, whether it may use cert-manager, the same way the
	// single-cluster controllers do. The managed-certificate path reports the reason when it may not.
	certManagerReadiness := certs.CertManagerReady(ctx, kubernetesClient.NewClient(mgr.GetClient()), mgr.GetRESTMapper(), GetWatchedNamespace(), allowedIssuers)

	// Create a new controller
	reconciler := newMultiClusterReplicaSetReconciler(ctx, mgr.GetClient(), imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, forceEnterprise, enableClusterMongoDBRoles, agentDebug, agentDebugImage, defaultArchitecture, defaultImageType, om.NewOpsManagerConnection, multicluster.ClustersMapToClientMap(memberClustersMap), omMetrics, certManagerReadiness)
	c, err := controller.New(util.MongoDbMultiClusterController, mgr, controller.Options{Reconciler: reconciler, MaxConcurrentReconciles: env.ReadIntOrDefault(util.MaxConcurrentReconcilesEnv, 1)}) // nolint:forbidigo
	if err != nil {
		return err
	}

	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &mdbmultiv1.MongoDBMultiCluster{}, &handler.EnqueueRequestForObject{}, predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldResource := e.ObjectOld.(*mdbmultiv1.MongoDBMultiCluster)
			newResource := e.ObjectNew.(*mdbmultiv1.MongoDBMultiCluster)

			oldSpecAnnotation := oldResource.GetAnnotations()[util.LastAchievedSpec]
			newSpecAnnotation := newResource.GetAnnotations()[util.LastAchievedSpec]

			// don't handle an update to just the previous spec annotation if they are not the same.
			// this prevents the operator triggering reconciliations on resource that it is updating itself.
			if !reflect.DeepEqual(oldSpecAnnotation, newSpecAnnotation) {
				return false
			}

			return reflect.DeepEqual(oldResource.GetStatus(), newResource.GetStatus())
		},
	}))
	if err != nil {
		return err
	}

	err = c.Watch(source.Channel[client.Object](OmUpdateChannel, &handler.EnqueueRequestForObject{}))
	if err != nil {
		return xerrors.Errorf("not able to setup OmUpdateChannel to listent to update events from OM: %s", err)
	}

	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &corev1.Secret{},
		&watch.ResourcesHandler{ResourceType: watch.Secret, ResourceWatcher: reconciler.resourceWatcher}))
	if err != nil {
		return err
	}

	// Watch the ConfigMaps the managed certificates take their CA inputs from, so that editing one
	// re-triggers the reconciliation that rebuilds the CA trust bundle.
	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &corev1.ConfigMap{},
		&watch.ResourcesHandler{ResourceType: watch.ConfigMap, ResourceWatcher: reconciler.resourceWatcher}))
	if err != nil {
		return err
	}

	// Watch operator-owned cert-manager Certificates so a Ready-status transition of certificate resources re-triggers
	// reconcile of the owning MongoDBMultiCluster. This is mainly useful if the renewal of certificate fails because
	// in that case just the status of certificate changes.
	if certManagerReadiness.Ready {
		if err := watch.MongoDBMultiCertificates(mgr, c); err != nil {
			return err
		}
	}

	if enableClusterMongoDBRoles {
		err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &rolev1.ClusterMongoDBRole{},
			&watch.ResourcesHandler{ResourceType: watch.ClusterMongoDBRole, ResourceWatcher: reconciler.resourceWatcher}))
		if err != nil {
			return err
		}
	}

	for clusterName, memberCluster := range memberClustersMap {
		err = c.Watch(source.Kind[client.Object](memberCluster.GetCache(), &appsv1.StatefulSet{}, &khandler.EnqueueRequestForOwnerMultiCluster{}, watch.PredicatesForMultiStatefulSet()))
		if err != nil {
			return xerrors.Errorf("failed to set StatefulSet watch on member cluster %s: %w", clusterName, err)
		}

		// The agent key Secret lives in the member cluster. Watch it there so key rotation
		// recomputes AgentSettingsHash and rolls the member-cluster pods.
		err = c.Watch(source.Kind[client.Object](memberCluster.GetCache(), &corev1.Secret{},
			&watch.ResourcesHandler{ResourceType: watch.Secret, ResourceWatcher: reconciler.resourceWatcher}))
		if err != nil {
			return xerrors.Errorf("failed to set Secret watch on member cluster %s: %w", clusterName, err)
		}
	}

	// the operator watches the member clusters' API servers to determine whether the clusters are healthy or not
	eventChannel := make(chan event.GenericEvent)
	memberClusterHealthChecker := memberwatch.MemberClusterHealthChecker{
		Cache:                 make(map[string]memberwatch.ClusterHealthChecker),
		HealthyStreak:         make(map[string]int),
		RequiredHealthyStreak: requiredHealthyStreak,
	}
	go memberClusterHealthChecker.WatchMemberClusterHealth(ctx, zap.S(), eventChannel, reconciler.client, memberClustersMap)

	err = c.Watch(source.Channel[client.Object](eventChannel, &handler.EnqueueRequestForObject{}))
	if err != nil {
		zap.S().Errorf("failed to watch for member cluster healthcheck: %s", err)
	}

	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &corev1.ConfigMap{},
		watch.ConfigMapEventHandler{
			ConfigMapName:      util.MemberListConfigMapName,
			ConfigMapNamespace: env.ReadOrPanic(util.CurrentNamespace), // nolint:forbidigo
		},
		predicate.ResourceVersionChangedPredicate{},
	))
	if err != nil {
		return err
	}

	zap.S().Infof("Registered controller %s", util.MongoDbMultiReplicaSetController)
	return err
}

// OnDelete cleans up Ops Manager state and all Kubernetes resources associated with this instance.
func (r *ReconcileMongoDbMultiReplicaSet) OnDelete(ctx context.Context, obj runtime.Object, log *zap.SugaredLogger) error {
	mrs := obj.(*mdbmultiv1.MongoDBMultiCluster)
	r.ReleaseOtelExporter(mrs.Status.Link, log)
	if mrs.IsReconciliationDisabled() {
		log.Infof("MongoDBMultiCluster %s/%s OnDelete skipped due to %s annotation",
			mrs.Namespace, mrs.Name, util.DisableReconciliationAnnotation)
		return nil
	}
	return r.deleteManagedResources(ctx, *mrs, log)
}

// cleanOpsManagerState removes the project configuration (processes, auth settings etc.) from the corresponding OM project.
func (r *ReconcileMongoDbMultiReplicaSet) cleanOpsManagerState(ctx context.Context, mrs mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec, log *zap.SugaredLogger) error {
	conn, err := connection.PrepareCleanupConnection(ctx, r.client, r.SecretClient, &mrs, r.omConnectionFactory, log)
	if err != nil {
		return err
	}
	if conn == nil {
		log.Debugf("Skipping Ops Manager cleanup for %s: no connection", mrs.Name)
		return nil
	}

	log.Infow("Removing replica set from Ops Manager", "config", mrs.Spec)

	processNames := make([]string, 0)
	err = conn.ReadUpdateDeployment(ctx,
		func(d om.Deployment) error {
			processNames = d.GetProcessNames(om.ReplicaSet{}, mrs.Name)

			if e := d.RemoveReplicaSetByName(mrs.Name, log); e != nil {
				log.Warnf("Failed to remove replica set from automation config: %s", e)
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

	// Stop the backup only when the user requested termination on deletion.
	// Otherwise keep the backup. Ops Manager can reject a host removal with
	// CANNOT_DELETE_HOST_BACKUP_ENABLED while the backup is enabled. Tolerating
	// that rejection lets the finalizer complete. The rejected host stays in
	// Ops Manager to anchor the backup.
	if mrs.Spec.Backup != nil && mrs.Spec.Backup.AutoTerminateOnDeletion {
		if err := backup.StopBackupIfEnabled(ctx, conn, conn, mrs.Name, backup.ReplicaSetType, log); err != nil {
			errs = errors.Join(errs, xerrors.Errorf("failed to stop backup. Continuing with cleanup: %w", err))
		}
	}

	keepBackup := mrs.Spec.Backup != nil && !mrs.Spec.Backup.AutoTerminateOnDeletion
	hostsToRemove, err := mrs.GetMultiClusterAgentHostnames(lastAchieved)
	if err != nil {
		errs = errors.Join(errs, xerrors.Errorf("failed to get multi-cluster agent hostnames. Continuing with cleanup: %w", err))
	}

	if len(hostsToRemove) > 0 {
		log.Infow("Stop monitoring removed hosts in Ops Manager", "removedHosts", hostsToRemove)
		maxRemainingHosts := 0
		if keepBackup {
			maxRemainingHosts = 1
		}
		if err := host.StopMonitoring(ctx, conn, hostsToRemove, maxRemainingHosts, log); err != nil {
			// StopMonitoring may fail with 401 if hosts are already removed or auth is misconfigured.
			errs = errors.Join(errs, xerrors.Errorf("failed to stop monitoring for hosts %v. Continuing with cleanup: %w", hostsToRemove, err))
		}
	}

	opts := authentication.Options{
		AuthoritativeSet: false,
		ProcessNames:     processNames,
		MongoDBResource:  types.NamespacedName{Namespace: mrs.GetNamespace(), Name: mrs.GetName()},
	}

	if err := authentication.Disable(ctx, r.client, conn, opts, true, log); err != nil {
		errs = errors.Join(errs, xerrors.Errorf("failed to disable authentication. Continuing with cleanup: %w", err))
	}

	if errs != nil {
		log.Warnf("Multi-cluster replica set cleanup from Ops Manager completed with errors")
	} else {
		log.Infof("Removed deployment %s from Ops Manager at %s", mrs.Name, conn.BaseURL())
	}
	return errs
}

// ensureManagedCertificates issues the cert-manager Certificates for a multi-cluster replica set and
// copies the operator-owned CA bundle ConfigMaps into every member cluster. All member clusters share
// one member certificate, so its SANs are the union across the clusters.
func (r *ReconcileMongoDbMultiReplicaSet) ensureManagedCertificates(
	ctx context.Context,
	mrs *mdbmultiv1.MongoDBMultiCluster,
	lastAchieved *mdbmultiv1.MongoDBMultiSpec,
	log *zap.SugaredLogger,
) workflow.Status {
	allOpts, err := r.managedCertOptions(mrs, lastAchieved)
	if err != nil {
		return workflow.Failed(err)
	}

	status, certsCondition, pruneApplied := certs.EnsureCertificatesAndCA(ctx, r.client, mrs, allOpts, log)
	// Record the certificate state on the resource so it is visible in the status, the same way the
	// replica set and sharded controllers do.
	mrs.SetStatusCondition(certsCondition)
	if !status.IsOK() {
		return status
	}

	if status := r.replicateManagedCABundlesInMemberClusters(ctx, mrs, log); !status.IsOK() {
		return status
	}

	return r.removeFulfilledPruneAnnotation(ctx, mrs, pruneApplied)
}

// managedCertOptions builds the single Options the multi-cluster replica set uses for its shared
// member and internal-cluster/agent certificates.
func (r *ReconcileMongoDbMultiReplicaSet) managedCertOptions(mrs *mdbmultiv1.MongoDBMultiCluster, lastAchieved *mdbmultiv1.MongoDBMultiSpec) ([]certs.Options, error) {
	clusterSpecList, err := mrs.GetClusterSpecItems(lastAchieved)
	if err != nil {
		return nil, err
	}
	return []certs.Options{certs.MultiReplicaSetManagedCertConfig(*mrs, memberClustersForManagedCert(mrs, clusterSpecList))}, nil
}

// memberClustersForManagedCert returns how many members the shared member certificate must cover, per member
// cluster. For each cluster it covers max(effective members for a reconcile, desired members), so a
// scale-up covers the target members from the first reconcile and the certificate is issued once,
// instead of being reissued at every one-member step. This is the multi-cluster equivalent of the
// replica set's MembersToCover.
func memberClustersForManagedCert(mrs *mdbmultiv1.MongoDBMultiCluster, effective mdb.ClusterSpecList) []certs.MemberCluster {
	sans := make([]certs.MemberCluster, 0, len(effective))
	for _, item := range effective {
		members := item.Members
		if desired := mrs.GetClusterSpecByName(item.ClusterName); desired != nil && desired.Members > members {
			members = desired.Members
		}
		sans = append(sans, certs.MemberCluster{
			ClusterNum:     mrs.ClusterNum(item.ClusterName),
			ClusterName:    item.ClusterName,
			Members:        members,
			ExternalDomain: mrs.Spec.GetExternalDomainForMemberCluster(item.ClusterName),
		})
	}
	return sans
}

// managedCABundleConfigMapNames returns the operator-owned CA bundle ConfigMap names for a resource in
// managed-certificate mode. Always the server bundle, plus the client bundle when the deployment has
// clientAuth certs.
func managedCABundleConfigMapNames(mrs *mdbmultiv1.MongoDBMultiCluster) []string {
	names := []string{certs.ManagedServerCABundleConfigMapName(mrs.Name)}
	if mrs.Spec.GetSecurity().RequiresX509ClientCerts() {
		names = append(names, certs.ManagedClientCABundleConfigMapName(mrs.Name))
	}
	return names
}

// replicateManagedCABundlesInMemberClusters copies the operator-owned CA bundle ConfigMaps from the
// central cluster into every healthy member cluster. The workload pods that live in the member clusters
// mount them, but the bundles are only produced centrally.
func (r *ReconcileMongoDbMultiReplicaSet) replicateManagedCABundlesInMemberClusters(
	ctx context.Context,
	mrs *mdbmultiv1.MongoDBMultiCluster,
	log *zap.SugaredLogger,
) workflow.Status {
	failedClusterNames, err := mrs.GetFailedClusterNames()
	if err != nil {
		return workflow.Failed(err)
	}

	targets := make([]certs.MemberClusterTarget, 0, len(r.memberClusterClientsMap))
	for clusterName, memberClient := range r.memberClusterClientsMap {
		if stringutil.Contains(failedClusterNames, clusterName) {
			continue
		}
		targets = append(targets, certs.MemberClusterTarget{Name: clusterName, Client: memberClient})
	}

	return certs.ReplicateManagedCABundlesToMemberClusters(
		ctx,
		r.client,
		mrs.Namespace,
		managedCABundleConfigMapNames(mrs),
		targets,
		certs.ManagedCertificateOwnerLabels(mrs),
		log,
	)
}

// deleteManagedCertificateObjectsInMemberClusters removes what operator-managed certificates created
// in every member cluster: the -pem secrets the pods mount and the copies of the CA bundles. They have
// no owner reference, because the resource lives in another cluster, so they are removed by label.
func (r *ReconcileMongoDbMultiReplicaSet) deleteManagedCertificateObjectsInMemberClusters(ctx context.Context, mrs mdbmultiv1.MongoDBMultiCluster, log *zap.SugaredLogger) error {
	var errs error
	for clusterName, memberClient := range r.memberClusterClientsMap {
		if err := deleteManagedCertificateObjectsInCluster(ctx, memberClient, clusterName, &mrs, log); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	return errs
}

// deleteManagedResources deletes resources across all member clusters that are owned by this MongoDBMultiCluster resource.
func (r *ReconcileMongoDbMultiReplicaSet) deleteManagedResources(ctx context.Context, mrs mdbmultiv1.MongoDBMultiCluster, log *zap.SugaredLogger) error {
	var errs error

	// AppDB-role CR deletion is a reverse-migration handover, not a deprovision:
	// the project and member-cluster resources are handed back to Ops Manager.
	if !mrs.IsRoleAppDB() {
		// Read-only: creating the state ConfigMap in a terminating namespace fails and would keep the finalizer.
		var lastAchieved *mdbmultiv1.MongoDBMultiSpec
		reconcileState, err := initializeMultiReplicaSetStateStore(ctx, r.client, &mrs, true, log)
		if err != nil {
			// Returning the error would keep the finalizer, and an unreadable state ConfigMap would block deletion forever.
			log.Warnf("Failed to read the deployment state, cleaning up from the legacy annotations: %s", err)
			legacyState, err := migrateToNewDeploymentState(&mrs)
			if err != nil {
				return errors.Join(errs, xerrors.Errorf("failed to read the deployment state from the annotations: %w", err))
			}
			lastAchieved = legacyState.LastAchievedSpec
			mrs.Spec.Mapping = legacyState.ClusterMapping
		} else {
			lastAchieved = reconcileState.deployment.LastAchievedSpec
		}

		if err := r.cleanOpsManagerState(ctx, mrs, lastAchieved, log); err != nil {
			errs = errors.Join(errs, err)
		}

		if err := r.deleteManagedCertificateObjects(ctx, &mrs, log); err != nil {
			errs = errors.Join(errs, err)
		}

		clusterSpecList, err := mrs.GetClusterSpecItems(lastAchieved)
		if err != nil {
			errs = errors.Join(errs, err)
		} else {
			for _, item := range clusterSpecList {
				clusterName := item.ClusterName
				clusterClient := r.memberClusterClientsMap[clusterName]
				if err := r.deleteClusterResources(ctx, clusterClient, clusterName, &mrs, log); err != nil {
					errs = errors.Join(errs, xerrors.Errorf("failed deleting dependant resources in cluster %s: %w", clusterName, err))
				}
			}
		}

		// After the StatefulSets are gone, because it removes the secrets their pods mount.
		if err := r.deleteManagedCertificateObjectsInMemberClusters(ctx, mrs, log); err != nil {
			errs = errors.Join(errs, err)
		}
	}

	r.resourceWatcher.RemoveDependentWatchedResources(mrs.ObjectKey())

	return errs
}

func sortClusterSpecList(clusterSpecList mdb.ClusterSpecList) {
	sort.SliceStable(clusterSpecList, func(i, j int) bool {
		return clusterSpecList[i].ClusterName < clusterSpecList[j].ClusterName
	})
}

func clusterSpecListsEqual(effective, desired mdb.ClusterSpecList) bool {
	// for purposes of comparison, we don't want to compare entries with 0 members
	effective = filterClusterSpecItem(effective, func(item mdb.ClusterSpecItem) bool {
		return item.Members > 0
	})
	desired = filterClusterSpecItem(desired, func(item mdb.ClusterSpecItem) bool {
		return item.Members > 0
	})

	// sort both actual and desired to match the effective and desired list version before comparing
	sortClusterSpecList(effective)
	sortClusterSpecList(desired)

	comparer := cmp.Comparer(func(x, y automationconfig.MemberOptions) bool {
		return true
	})

	return cmp.Equal(effective, desired, comparer)
}

// filterClusterSpecItem filters items out of a list based on provided predicate.
func filterClusterSpecItem(items mdb.ClusterSpecList, fn func(item mdb.ClusterSpecItem) bool) mdb.ClusterSpecList {
	var result mdb.ClusterSpecList
	for _, item := range items {
		if fn(item) {
			result = append(result, item)
		}
	}
	return result
}
