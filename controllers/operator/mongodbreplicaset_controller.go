package operator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	stdErrors "errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	rolev1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/role"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	mdbstatus "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/backup"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/deployment"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/host"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/replicaset"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/agents"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/authentication"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connection"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstringsecret"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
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
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/annotations"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/configmap"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	pkgMigration "github.com/mongodb/mongodb-kubernetes/pkg/migration"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/tls"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/constants"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/generate"
	util_int "github.com/mongodb/mongodb-kubernetes/pkg/util/int"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/maputil"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/scale"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault/vaultwatcher"
)

// ReconcileMongoDbReplicaSet reconciles a MongoDB with a type of ReplicaSet.
// WARNING: do not put any mutable state into this struct.
// Controller runtime uses and shares a single instance of it.
type ReconcileMongoDbReplicaSet struct {
	*ReconcileCommonController
	omConnectionFactory       om.ConnectionFactory
	imageUrls                 images.ImageUrls
	forceEnterprise           bool
	enableClusterMongoDBRoles bool

	initDatabaseNonStaticImageVersion string
	databaseNonStaticImageVersion     string

	agentDebug          bool
	agentDebugImage     string
	mongodbProxyImage   string
	imagePullPolicy     corev1.PullPolicy
	defaultArchitecture architectures.DefaultArchitecture
	defaultImageType    architectures.ImageType

	// certManagerReadiness is used to make sure the managed-certificate path fails with
	// a clear message when certmanager is not ready, instead of trying and getting a permission error.
	certManagerReadiness certs.CertManagerReadiness
}

type replicaSetDeploymentState struct {
	LastAchievedSpec         *mdbv1.MongoDbSpec
	LastReconcileMemberCount int
	LastConfiguredRoles      []string
}

var _ reconcile.Reconciler = &ReconcileMongoDbReplicaSet{}

// ReplicaSetReconcilerHelper contains state and logic for a SINGLE reconcile execution.
// This object is NOT shared between reconcile invocations.
type ReplicaSetReconcilerHelper struct {
	resource               *mdbv1.MongoDB
	deploymentState        *replicaSetDeploymentState
	reconciler             *ReconcileMongoDbReplicaSet
	log                    *zap.SugaredLogger
	automationAgentVersion string
	// rolloutStatus is set while the static-ga member pods are being replaced: the reconcile cannot finish yet.
	rolloutStatus workflow.Status
}

func (r *ReconcileMongoDbReplicaSet) newReconcilerHelper(
	ctx context.Context,
	rs *mdbv1.MongoDB,
	log *zap.SugaredLogger,
) (*ReplicaSetReconcilerHelper, error) {
	helper := &ReplicaSetReconcilerHelper{
		resource:   rs,
		reconciler: r,
		log:        log,
	}

	if err := helper.initialize(); err != nil {
		return nil, err
	}

	return helper, nil
}

// readState abstract reading the state of the resource that we store on the cluster between reconciliations.
func (r *ReplicaSetReconcilerHelper) readState() (*replicaSetDeploymentState, error) {
	// Try to get the last achieved spec from annotations and store it in state
	lastAchievedSpec, err := r.resource.GetLastSpec()
	if err != nil {
		return nil, err
	}

	// Read current member count from Status once at initialization. This provides a stable view throughout
	// reconciliation and prepares for eventually storing this in ConfigMap state instead of ephemeral status.
	lastReconcileMemberCount := r.resource.Status.Members

	lastConfiguredRoles, err := r.resource.GetLastConfiguredRoles()
	if err != nil {
		return nil, err
	}

	return &replicaSetDeploymentState{
		LastAchievedSpec:         lastAchievedSpec,
		LastReconcileMemberCount: lastReconcileMemberCount,
		LastConfiguredRoles:      lastConfiguredRoles,
	}, nil
}

// getVaultAnnotations gets vault secret version annotations to write to the CR.
func (r *ReplicaSetReconcilerHelper) getVaultAnnotations(projectID string) map[string]string {
	if !vault.IsVaultSecretBackend() {
		return nil
	}

	vaultMap := make(map[string]string)
	secrets := r.resource.GetSecretsMountedIntoDBPod(projectID)

	for _, s := range secrets {
		path := fmt.Sprintf("%s/%s/%s", r.reconciler.VaultClient.DatabaseSecretMetadataPath(),
			r.resource.Namespace, s)
		vaultMap = merge.StringToStringMap(vaultMap, r.reconciler.VaultClient.GetSecretAnnotation(path))
	}

	path := fmt.Sprintf("%s/%s/%s", r.reconciler.VaultClient.OperatorScretMetadataPath(),
		r.resource.Namespace, r.resource.Spec.Credentials)
	vaultMap = merge.StringToStringMap(vaultMap, r.reconciler.VaultClient.GetSecretAnnotation(path))

	return vaultMap
}

func (r *ReplicaSetReconcilerHelper) initialize() error {
	state, err := r.readState()
	if err != nil {
		return xerrors.Errorf("failed to initialize replica set state: %w", err)
	}
	r.deploymentState = state
	return nil
}

// updateStatus is a pass-through method that calls the reconciler updateStatus.
// In the future (multi-cluster epic), this will be enhanced to write deployment state to ConfigMap after every status
// update (similar to sharded cluster pattern), but for now it just delegates to maintain the same architecture.
func (r *ReplicaSetReconcilerHelper) updateStatus(ctx context.Context, status workflow.Status, statusOptions ...mdbstatus.Option) (reconcile.Result, error) {
	return r.reconciler.updateStatus(ctx, r.resource, status, r.log, statusOptions...)
}

// Reconcile performs the full reconciliation logic for a replica set.
// This is the main entry point for all reconciliation work and contains all
// state and logic specific to a single reconcile execution.
func (r *ReplicaSetReconcilerHelper) Reconcile(ctx context.Context) (reconcile.Result, error) {
	rs := r.resource
	log := r.log
	reconciler := r.reconciler

	// === 1. Initial Checks and setup
	log.Info("-> ReplicaSet.Reconcile")
	log.Infow("ReplicaSet.Spec", "spec", rs.Spec, "desiredReplicas", scale.ReplicasThisReconciliation(rs), "isScaling", scale.IsStillScaling(rs))
	log.Infow("ReplicaSet.Status", "status", rs.Status)

	if err := rs.ProcessValidationsOnReconcile(nil); err != nil {
		return r.updateStatus(ctx, workflow.Invalid("%s", err.Error()))
	}
	if err := architectures.ValidateDatabaseImageType(rs.GetAnnotations(), reconciler.defaultArchitecture, reconciler.defaultImageType); err != nil {
		return r.updateStatus(ctx, workflow.Invalid("%s", err.Error()))
	}
	if warning := databaseContainerImageTypeAnnotationWarning(rs.GetAnnotations(), reconciler.defaultArchitecture); warning != "" {
		log.Warn(warning)
		rs.AddWarningIfNotExists(mdbstatus.Warning(warning))
	}

	projectConfig, credsConfig, err := project.ReadConfigAndCredentials(ctx, reconciler.client, reconciler.SecretClient, rs, log)
	if err != nil {
		return r.updateStatus(ctx, workflow.Failed(err))
	}
	if err := reconciler.ensureFinalizer(ctx, rs, util.MongoDBFinalizer, log); err != nil {
		return r.updateStatus(ctx, workflow.Failed(err))
	}

	conn, agentApiKey, err := connection.PrepareOpsManagerConnection(ctx, reconciler.SecretClient, projectConfig, credsConfig, reconciler.omConnectionFactory, rs.Namespace, true, log)
	if err != nil {
		return r.updateStatus(ctx, workflow.Failed(xerrors.Errorf("failed to prepare Ops Manager connection: %w", err)))
	}

	if !architectures.IsRunningStaticArchitecture(rs.Annotations, reconciler.defaultArchitecture) {
		agents.UpgradeIfNeeded(ctx, rs, conn)
	}

	if rs.IsRoleAppDB() {
		appDBStatefulSetOwnershipStatus := r.ensureAppDBStatefulSetOwnership(ctx, rs)
		if !appDBStatefulSetOwnershipStatus.IsOK() {
			return r.updateStatus(ctx, appDBStatefulSetOwnershipStatus)
		}

		if err := r.claimAppDBRoleSecrets(ctx, rs); err != nil {
			return r.updateStatus(ctx, workflow.Failed(err))
		}
	}

	reconciler.SetupCommonWatchers(rs, nil, nil, rs.Name)
	reconciler.resourceWatcher.AddWatchedResourceIfNotAdded(mdbv1.AgentAPIKeySecretName(conn.GroupID()), rs.Namespace, watch.Secret, rs.ObjectKey())
	reconciler.watchUserClientCertificateSecrets(ctx, rs, log)

	reconcileResult := checkIfHasExcessProcesses(ctx, conn, rs.GetReplicaSetName(), rs.Spec.GetExternalMemberProcessNames(), log)
	if !reconcileResult.IsOK() {
		return r.updateStatus(ctx, reconcileResult)
	}

	if status := validateMongoDBResource(ctx, rs, conn); !status.IsOK() {
		return r.updateStatus(ctx, status)
	}

	// Checking for drift in external members
	if status := checkExternalMembersDrift(ctx, conn, rs.Spec.GetExternalMembers()); !status.IsOK() {
		return r.updateStatus(ctx, status)
	}

	// Validations for the pre-existing AC in case of migration (TLS mode, voting-members limit).
	if status := validateACForMigration(ctx, conn, rs); !status.IsOK() {
		return r.updateStatus(ctx, status)
	}

	if status := controlledfeature.EnsureFeatureControls(ctx, *rs, conn, conn.OpsManagerVersion(), log); !status.IsOK() {
		return r.updateStatus(ctx, status)
	}

	if err := connection.EnsureTargetAutomationConfigSeeded(ctx, conn, rs.Status.ProjectId, projectConfig, credsConfig, reconciler.omConnectionFactory, log); err != nil {
		return r.updateStatus(ctx, workflow.Failed(err))
	}

	var automationAgentVersion string
	if architectures.IsRunningStaticArchitecture(rs.Annotations, r.reconciler.defaultArchitecture) {
		// In case the Agent *is* overridden, its version will be merged into the StatefulSet. The merging process
		// happens after creating the StatefulSet definition.
		if !rs.IsAgentImageOverridden() {
			automationAgentVersion, err = r.reconciler.getAgentVersion(ctx, conn, conn.OpsManagerVersion().VersionString, false, log)
			if err != nil {
				log.Errorf("Impossible to get agent version, please override the agent image by providing a pod template")
				return r.updateStatus(ctx, workflow.Failed(xerrors.Errorf("Failed to get agent version: %w", err)))
			}
		}
	}
	r.automationAgentVersion = automationAgentVersion

	// === 2. Auth and Certificates
	// Get certificate paths for later use
	rsCertsConfig := certs.ReplicaSetConfig(*rs)

	// If managedCertificate is enabled (spec.security.managedCertificate), the certs required
	// for this workload (the resource that's being reconciled) need to be created before the
	// rest of the workflow reads the resulting cert secrets.
	if rs.GetSecurity().IsManagedCertificateEnabled() {
		// make sure cert-manager is installed and operator has appropriate authz before
		// doing anything related to cert-manager resources.
		if !r.reconciler.certManagerReadiness.Ready {
			return r.updateStatus(ctx, workflow.Failed(xerrors.New(
				r.reconciler.certManagerReadiness.UnavailableMessage())))
		}
		// make sure the operator is configured to allow the issuers the resource points at.
		if err := r.reconciler.certManagerReadiness.ValidateManagedCertificateIssuers(rs.GetSecurity(), ""); err != nil {
			return r.updateStatus(ctx, workflow.Failed(err))
		}

		status, certsCondition, pruneApplied := certs.EnsureCertificatesAndCA(
			ctx,
			reconciler.client,
			rs,
			[]certs.Options{rsCertsConfig},
			log,
		)

		rs.SetStatusCondition(certsCondition)
		if !status.IsOK() {
			return r.updateStatus(ctx, status)
		}
		if status := reconciler.removeFulfilledPruneAnnotation(ctx, rs, pruneApplied); !status.IsOK() {
			return r.updateStatus(ctx, status)
		}
	}

	var databaseSecretPath string
	if reconciler.VaultClient != nil {
		databaseSecretPath = reconciler.VaultClient.DatabaseSecretPath()
	}
	currentAgentAuthMode, err := conn.GetAgentAuthMode(ctx)
	if err != nil {
		return r.updateStatus(ctx, workflow.Failed(xerrors.Errorf("failed to get agent auth mode: %w", err)))
	}
	security := rs.GetSecurity()
	agentCertSecretName := security.AgentClientCertificateSecretName(rs.Name)
	tlsCertHash := enterprisepem.ReadHashFromSecret(ctx, reconciler.SecretClient, rs.Namespace, rsCertsConfig.CertSecretName, databaseSecretPath, log)
	internalClusterCertHash := enterprisepem.ReadHashFromSecret(ctx, reconciler.SecretClient, rs.Namespace, rsCertsConfig.InternalClusterSecretName, databaseSecretPath, log)
	agentCertHash, defaultAgentCertPath := reconciler.agentCertHashAndPath(ctx, log, rs.Namespace, agentCertSecretName, databaseSecretPath)
	if security.IsManagedCertificateEnabled() && !rs.IsMigrationDryRun() {
		// A prune can coincide with cert-manager renewing the clusterfile. The authentication
		// reconcile publishes its path and waits for agents before the StatefulSet reconcile.
		if status := r.ensureReplicaSetPEMs(ctx, currentAgentAuthMode); !status.IsOK() {
			return r.updateStatus(ctx, status)
		}
		files := map[string]string{rsCertsConfig.CertSecretName: tlsCertHash}
		if security.Authentication != nil && security.Authentication.Enabled {
			if security.GetInternalClusterAuthenticationMode() == util.X509 {
				files[rsCertsConfig.InternalClusterSecretName] = internalClusterCertHash
			}
			if security.ShouldUseX509(currentAgentAuthMode) || security.ShouldUseClientCertificates() {
				files[agentCertSecretName] = agentCertHash
			}
		}
		for name, hash := range files {
			key := kube.ObjectKey(rs.Namespace, name+certs.OperatorGeneratedCertSuffix)
			data, err := reconciler.ReadBinarySecret(ctx, key, databaseSecretPath)
			if err != nil && !errors.IsNotFound(err) {
				return r.updateStatus(ctx, workflow.Failed(err))
			}
			if hash == "" || string(data[util.LatestHashSecretKey]) != hash || len(data[hash]) == 0 {
				return r.updateStatus(ctx, workflow.Pending("Waiting for managed PEM Secret %s to contain the current certificate", key))
			}
		}
	}

	tlsCertPath := ""
	internalClusterCertPath := ""
	if internalClusterCertHash != "" {
		internalClusterCertPath = fmt.Sprintf("%s%s", util.InternalClusterAuthMountPath, internalClusterCertHash)
	}
	if tlsCertHash != "" {
		tlsCertPath = fmt.Sprintf("%s/%s", util.TLSCertMountPath, tlsCertHash)
	}

	prometheusCertHash, err := certs.EnsureTLSCertsForPrometheus(ctx, reconciler.SecretClient, rs.GetNamespace(), rs.GetPrometheus(), certs.Database, log)
	if err != nil {
		return r.updateStatus(ctx, workflow.Failed(xerrors.Errorf("could not generate certificates for Prometheus: %w", err)))
	}

	agentCertPath := EffectiveAgentCertPEMPath(defaultAgentCertPath, rs.Spec.GetSecurity())

	managedServerCABundleHash, managedClientCABundleHash, err := managedDatabaseCABundleHashes(ctx, reconciler.client, rs.Spec.GetSecurity(), rs.Name, rs.Namespace)
	if err != nil {
		return r.updateStatus(ctx, workflow.Failed(err))
	}

	podVars := newPodVars(conn, projectConfig, rs.Spec.LogLevel)
	agentCredentialHash, err := create.AgentCredentialHash(ctx, reconciler.SecretClient, rs.Namespace, construct.DatabaseAgentSettingsSource(*rs), podVars.BaseURL, podVars.ProjectID)
	if err != nil {
		return r.updateStatus(ctx, create.AgentCredentialStatus(err, "failed to prepare StatefulSet"))
	}

	deploymentOpts := deploymentOptionsRS{
		tlsCertHash:               tlsCertHash,
		internalClusterCertHash:   internalClusterCertHash,
		prometheusCertHash:        prometheusCertHash,
		agentCertPath:             agentCertPath,
		agentCertHash:             agentCertHash,
		currentAgentAuthMode:      currentAgentAuthMode,
		managedServerCABundleHash: managedServerCABundleHash,
		managedClientCABundleHash: managedClientCABundleHash,
		agentCredentialHash:       agentCredentialHash,
	}

	// 3. Search Overrides
	// Apply search overrides early so searchCoordinator role is present before ensureRoles runs
	// This must happen before the ordering logic to ensure roles are synced regardless of order
	shouldMirrorKeyfileForMongot, err := r.applySearchOverrides(ctx)
	if err != nil {
		return r.updateStatus(ctx, workflow.Failed(err))
	}

	// A scale-down waits for a static-ga rollout; recovery below would otherwise apply it too.
	if architectures.IsRunningStaticGAArchitecture(rs.Annotations, reconciler.defaultArchitecture) && scale.IsScalingDown(rs) {
		if held, status := r.scaleDownHeldForRollout(ctx, conn); held {
			return r.updateStatus(ctx, status)
		}
	}

	// 4. Recovery
	// Recovery prevents some deadlocks that can occur during reconciliation, e.g. the setting of an incorrect automation
	// configuration and a subsequent attempt to overwrite it later, the operator would be stuck in Pending phase.
	// See CLOUDP-189433 and CLOUDP-229222 for more details.
	// Recovery is skipped when a migration dry-run is active.
	isDryRun := rs.IsMigrationDryRun()
	stsOptions := r.buildStatefulSetOptions(conn, projectConfig, deploymentOpts)
	managedCABundleChange := false
	adoptingManagedTLS := isLegacyTLSAdoption(r.deploymentState.LastAchievedSpec, rs.GetSecurity()) ||
		(rs.IsRoleAppDB() && rs.GetSecurity().IsManagedCertificateEnabled() && r.deploymentState.LastAchievedSpec == nil)
	if !isDryRun && !adoptingManagedTLS && managedServerCABundleHash != "" {
		managedCABundleChange, err = managedCABundleHashChangeRequiresAutomationConfigFirst(ctx, reconciler.client, *rs, stsOptions(*rs))
		if err != nil {
			return r.updateStatus(ctx, workflow.Failed(err))
		}
	}
	if !isDryRun && !adoptingManagedTLS && !managedCABundleChange && recovery.ShouldTriggerRecovery(rs.Status.Phase != mdbstatus.PhaseRunning, rs.Status.LastTransition) {
		log.Warnf("Triggering Automatic Recovery. The MongoDB resource %s/%s is in %s state since %s", rs.Namespace, rs.Name, rs.Status.Phase, rs.Status.LastTransition)
		automationConfigStatus := r.updateOmDeploymentRs(ctx, conn, r.deploymentState.LastReconcileMemberCount, tlsCertPath, internalClusterCertPath, deploymentOpts, shouldMirrorKeyfileForMongot, true, true, false).OnErrorPrepend("failed to create/update (Ops Manager reconciliation phase):")
		reconcileStatus := r.reconcileMemberResources(ctx, conn, projectConfig, deploymentOpts, r.deploymentState.LastConfiguredRoles)
		if !reconcileStatus.IsOK() {
			log.Errorf("Recovery failed because of reconcile errors, %v", reconcileStatus)
		}
		if !automationConfigStatus.IsOK() {
			log.Errorf("Recovery failed because of Automation Config update errors, %v", automationConfigStatus)
		}
	}

	// 5a. Connectivity dry-run: launch a validation Job without touching OM or StatefulSets.
	if isDryRun {
		// let's not block OM UI in case the customer needs to fix something to get their
		// dry-run to pass.
		if result := controlledfeature.ClearFeatureControls(ctx, conn, conn.OpsManagerVersion(), log); !result.IsOK() {
			result.Log(log)
			log.Warnf("Failed to clear feature control from group: %s", conn.GroupID())
		}
		operatorImage, imgStatus := opMigration.ResolveOperatorImage(r.reconciler.imageUrls)
		if !imgStatus.IsOK() {
			return r.updateStatus(ctx, imgStatus, imgStatus.StatusOptions()...)
		}
		return r.runConnectivityValidationDryRun(ctx, conn, projectConfig, rs.Spec.ExternalMembers, rs, deploymentOpts, operatorImage, log)
	}

	reconciler.EnsureOtelExporterForDeployment(conn, agentApiKey, rs.Status.Link, rs, log)

	if status := controlledfeature.EnsureFeatureControls(ctx, *rs, conn, conn.OpsManagerVersion(), log); !status.IsOK() {
		return r.updateStatus(ctx, status)
	}

	// Going back from an unfinished migration to managed certificates changes the order of the
	// updates below, and is refused when it isn't safe.
	rollingBackMigration, rollbackStatus := r.unfinishedMigrationRollback(ctx, stsOptions(*rs).GetStatefulSetName())
	if !rollbackStatus.IsOK() {
		return r.updateStatus(ctx, rollbackStatus)
	}

	// 5. Actual reconciliation execution, Ops Manager and kubernetes resources update
	publishAutomationConfigFirst := !adoptingManagedTLS && (managedCABundleChange || publishAutomationConfigFirst(ctx, reconciler.client, *rs, r.deploymentState.LastAchievedSpec, r.buildStatefulSetOptions(conn, projectConfig, deploymentOpts)(*rs), reconciler.defaultArchitecture, log))

	updateAutomationConfig := func(waitForReadyState bool) workflow.Status {
		// Going back from an unfinished migration, the first update doesn't fail when the agents don't reach
		// goal state: they may be stuck on the managed files, and only this update, which names the legacy
		// files again, gets them going. Like recovery, it waits the usual time and then writes anyway.
		skipAgentWaits := rollingBackMigration && !waitForReadyState
		return r.updateOmDeploymentRs(ctx, conn, r.deploymentState.LastReconcileMemberCount, tlsCertPath, internalClusterCertPath, deploymentOpts, shouldMirrorKeyfileForMongot, false, waitForReadyState, skipAgentWaits).OnErrorPrepend("failed to create/update (Ops Manager reconciliation phase):")
	}
	reconcileStatefulSet := func() workflow.Status {
		st := r.reconcileMemberResources(ctx, conn, projectConfig, deploymentOpts, r.deploymentState.LastConfiguredRoles)
		if !st.IsOK() {
			r.reconciler.logAgentErrors(ctx, rs, conn, log)
		}
		return st
	}

	// Going back from an unfinished migration takes the same steps as a managed CA change: update the
	// automation config without waiting, roll the pods, then update it again and wait.
	status := reconcileDatabaseRollout(publishAutomationConfigFirst, managedCABundleChange || rollingBackMigration, updateAutomationConfig, reconcileStatefulSet)

	if !status.IsOK() {
		return r.updateStatus(ctx, status)
	}

	// A static-ga rollout outlives this reconcile: report its progress and requeue until the members are replaced.
	if r.rolloutStatus != nil && !r.rolloutStatus.IsOK() {
		return r.updateStatus(ctx, r.rolloutStatus)
	}

	// === 6. Final steps
	if scale.IsStillScaling(rs) {
		return r.updateStatus(ctx, workflow.Pending("Continuing scaling operation for ReplicaSet %s, desiredMembers=%d, currentMembers=%d", rs.ObjectKey(), rs.DesiredReplicas(), scale.ReplicasThisReconciliation(rs)), mdbstatus.MembersOption(rs))
	}

	// Get lastspec, vault annotations when needed and write them to the resource.
	// These operations should only be performed on successful reconciliations.
	// The state of replica sets is currently split between the annotations and the member count in status. Both should
	// be migrated to config maps
	annotationsToAdd, err := getAnnotationsForResource(r.resource)
	if err != nil {
		return r.updateStatus(ctx, workflow.Failed(xerrors.Errorf("could not get resource annotations: %w", err)))
	}

	maps.Copy(annotationsToAdd, r.getVaultAnnotations(conn.GroupID()))

	roleAnnotation, _, err := r.reconciler.getRoleAnnotation(ctx, r.resource.Spec.DbCommonSpec, r.reconciler.enableClusterMongoDBRoles, kube.ObjectKeyFromApiObject(r.resource))
	if err != nil {
		return r.updateStatus(ctx, workflow.Failed(err))
	}
	maps.Copy(annotationsToAdd, roleAnnotation)

	if err := annotations.SetAnnotations(ctx, r.resource, annotationsToAdd, r.reconciler.client); err != nil {
		return r.updateStatus(ctx, workflow.Failed(xerrors.Errorf("could not update resource annotations: %w", err)))
	}

	connStringHostnames := rs.GetRSHostnamesAndPorts()
	extHostnames := rs.GetExternalMembersHostnames()
	connStringHostnames = append(connStringHostnames, extHostnames...)
	if err := connectionstringsecret.PublishForMongoDB(ctx, r.reconciler.client, rs, connStringHostnames); err != nil {
		return r.updateStatus(ctx, workflow.Failed(xerrors.Errorf("failed to publish connection string secret: %w", err)))
	}

	// The members are now running with the widened trust bundle (the reconcile above published it
	// and waited for the agents), so a leaf can safely move to a rotated self-signed CA. The pod
	// annotation gate also covers OnDelete StatefulSets: the operator must not re-issue while any
	// member still runs with the previous bundle.
	managedCABundleRolled, err := managedCABundlePodsRolled(ctx, reconciler.client, rs.Namespace, rs.Name, deploymentOpts.managedServerCABundleHash, deploymentOpts.managedClientCABundleHash)
	if err != nil {
		return r.updateStatus(ctx, workflow.Failed(xerrors.Errorf("failed to check the managed CA bundle rollout: %w", err)))
	}
	if !managedCABundleRolled {
		return r.updateStatus(ctx, workflow.Pending("Waiting for every member to roll onto the managed CA bundle before re-issuing its certificate"))
	}
	if err := certs.ReissueLeavesOnRotatedSelfSignedCA(ctx, reconciler.client, rs, []certs.Options{rsCertsConfig}, log); err != nil {
		log.Warnf("Failed to re-issue certificates after a self-signed CA rotation: %s", err)
	}

	log.Infof("Finished reconciliation for MongoDbReplicaSet! %s", completionMessage(conn.BaseURL(), conn.GroupID()))
	return r.updateStatus(ctx, workflow.OK(), mdbstatus.NewBaseUrlOption(deployment.Link(conn.BaseURL(), conn.GroupID())), mdbstatus.NewProjectIdOption(conn.GroupID()), mdbstatus.MembersOption(rs), mdbstatus.NewPVCsStatusOptionEmptyStatus())
}

func newReplicaSetReconciler(
	ctx context.Context,
	kubeClient client.Client,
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
	omFunc om.ConnectionFactory,
	omMetrics OMMetricsMultiplexer,
	certManagerReadiness certs.CertManagerReadiness,
) *ReconcileMongoDbReplicaSet {
	return &ReconcileMongoDbReplicaSet{
		ReconcileCommonController: NewReconcileCommonController(ctx, kubeClient, omMetrics),
		omConnectionFactory:       omFunc,
		imageUrls:                 imageUrls,
		forceEnterprise:           forceEnterprise,
		enableClusterMongoDBRoles: enableClusterMongoDBRoles,

		initDatabaseNonStaticImageVersion: initDatabaseNonStaticImageVersion,
		databaseNonStaticImageVersion:     databaseNonStaticImageVersion,

		agentDebug:           agentDebug,
		agentDebugImage:      agentDebugImage,
		mongodbProxyImage:    mongodbProxyImage,
		imagePullPolicy:      imagePullPolicy,
		defaultArchitecture:  defaultArchitecture,
		defaultImageType:     defaultImageType,
		certManagerReadiness: certManagerReadiness,
	}
}

type deploymentOptionsRS struct {
	tlsCertHash             string
	internalClusterCertHash string
	agentCertPath           string
	agentCertHash           string
	agentCredentialHash     string
	prometheusCertHash      string
	currentAgentAuthMode    string
	// managedServerCABundleHash and managedClientCABundleHash are the hashes of the managed CA
	// bundles the members mount, empty when managed certificates are off.
	managedServerCABundleHash string
	managedClientCABundleHash string
	// externalAgentVersion is set during OM reconcile when len(spec.GetExternalMembers()) > 0.
	externalAgentVersion string
}

// Generic Kubernetes Resources
// +kubebuilder:rbac:groups=core,resources=namespaces,verbs=list;watch,namespace=placeholder
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;delete,namespace=placeholder
// +kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update,namespace=placeholder
// +kubebuilder:rbac:groups=core,resources={secrets,configmaps},verbs=get;list;watch;create;delete;update,namespace=placeholder
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=create;get;list;watch;delete;update,namespace=placeholder
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=create;get;list;watch;delete,namespace=placeholder

// MongoDB Resource
// +kubebuilder:rbac:groups=mongodb.com,resources={mongodb,mongodb/status,mongodb/finalizers},verbs=*,namespace=placeholder

// Setting up a webhook
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingwebhookconfigurations,verbs=get;create;update;delete

// Certificate generation
// +kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests,verbs=get;create;list;watch

// Reconcile reads that state of the cluster for a MongoDbReplicaSet object and makes changes based on the state read
// and what is in the MongoDbReplicaSet.Spec
func (r *ReconcileMongoDbReplicaSet) Reconcile(ctx context.Context, request reconcile.Request) (res reconcile.Result, e error) {
	log := zap.S().With("ReplicaSet", request.NamespacedName)
	rs := &mdbv1.MongoDB{}

	if reconcileResult, err := r.prepareResourceForReconciliation(ctx, request, rs, log); err != nil {
		if errors.IsNotFound(err) {
			return workflow.Invalid("Object for reconciliation not found").ReconcileResult()
		}
		return reconcileResult, err
	}

	if !rs.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, rs, util.MongoDBFinalizer, r, log)
	}

	if rs.IsReconciliationDisabled() {
		log.Infof("MongoDB %s/%s reconciliation disabled by %s annotation; skipping",
			rs.Namespace, rs.Name, util.DisableReconciliationAnnotation)
		return reconcile.Result{}, nil
	}

	// warn if managedCertificate.client is set but not really required/used by the operator
	rs.SetWarnings(certs.UnusedClientConfigured(rs))

	// Create helper for THIS reconciliation
	helper, err := r.newReconcilerHelper(ctx, rs, log)
	if err != nil {
		return r.updateStatus(ctx, rs, workflow.Failed(err), log)
	}

	// Delegate all reconciliation logic to helper
	return helper.Reconcile(ctx)
}

func getHostnameOverrideConfigMapForReplicaset(mdb *mdbv1.MongoDB) corev1.ConfigMap {
	data := make(map[string]string)

	if mdb.Spec.DbCommonSpec.GetExternalDomain() != nil {
		hostnames, names := dns.GetDNSNames(mdb.Name, "", mdb.GetObjectMeta().GetNamespace(), mdb.Spec.GetClusterDomain(), mdb.Spec.Members, mdb.Spec.DbCommonSpec.GetExternalDomain())
		for i := range hostnames {
			data[names[i]] = hostnames[i]
		}
	}

	cm := corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-hostname-override", mdb.Name),
			Namespace: mdb.Namespace,
		},
		Data: data,
	}
	return cm
}

func (r *ReplicaSetReconcilerHelper) reconcileHostnameOverrideConfigMap(ctx context.Context, log *zap.SugaredLogger, getUpdateCreator configmap.GetUpdateCreator) error {
	if r.resource.Spec.DbCommonSpec.GetExternalDomain() == nil {
		return nil
	}

	cm := getHostnameOverrideConfigMapForReplicaset(r.resource)
	err := configmap.CreateOrUpdate(ctx, getUpdateCreator, cm)
	if err != nil && !errors.IsAlreadyExists(err) {
		return xerrors.Errorf("failed to create configmap: %s, err: %w", cm.Name, err)
	}
	log.Infof("Successfully ensured configmap: %s", cm.Name)

	return nil
}

// reconcileMemberResources handles the synchronization of kubernetes resources, which can be statefulsets, services etc.
// All the resources required in the k8s cluster (as opposed to the automation config) for creating the replicaset
// should be reconciled in this method.
func (r *ReplicaSetReconcilerHelper) reconcileMemberResources(ctx context.Context, conn om.Connection, projectConfig mdbv1.ProjectConfig, deploymentOptions deploymentOptionsRS, lastConfiguredRoles []string) workflow.Status {
	rs := r.resource
	reconciler := r.reconciler
	log := r.log

	// Reconcile hostname override ConfigMap
	if err := r.reconcileHostnameOverrideConfigMap(ctx, log, r.reconciler.client); err != nil {
		return workflow.Failed(xerrors.Errorf("failed to reconcile hostname override ConfigMap: %w", err))
	}

	// Ensure roles are properly configured
	if status := reconciler.ensureRoles(ctx, rs.Spec.DbCommonSpec, reconciler.enableClusterMongoDBRoles, conn, kube.ObjectKeyFromApiObject(rs), lastConfiguredRoles, log); !status.IsOK() {
		return status
	}

	return r.reconcileStatefulSet(ctx, conn, projectConfig, deploymentOptions)
}

// unfinishedMigrationRollback reports whether the customer removed managedCertificate before the
// migration from legacy TLS reached Running, and if so makes sure it is safe to go back.
// scaleDownHeldForRollout keeps a static-ga scale-down from removing a member while member pods are still being
// replaced: with one member stopped for its replacement, removing another could cost the majority. The rollout
// itself goes on.
func (r *ReplicaSetReconcilerHelper) scaleDownHeldForRollout(ctx context.Context, conn om.Connection) (bool, workflow.Status) {
	rs := r.resource
	sts, err := r.reconciler.client.GetStatefulSet(ctx, rs.ObjectKey())
	if err != nil {
		if errors.IsNotFound(err) {
			return false, workflow.OK()
		}
		return true, workflow.Failed(err)
	}
	pods := &corev1.PodList{}
	if err := r.reconciler.client.List(ctx, pods, client.InNamespace(rs.Namespace), client.MatchingLabels(sts.Spec.Selector.MatchLabels)); err != nil {
		return true, workflow.Failed(err)
	}
	updated := 0
	for _, pod := range pods.Items {
		if pod.Labels[controllerRevisionHashLabel] == sts.Status.UpdateRevision {
			updated++
		}
	}
	if updated == len(pods.Items) {
		return false, workflow.OK()
	}
	if status := r.coordinateRestarts(ctx, conn, sts.Generation); !status.IsOK() {
		return true, status
	}
	return true, workflow.Pending("Holding the scale-down of replica set %s until every pod is replaced (%d/%d updated)", rs.Name, updated, len(pods.Items)).WithRetry(10)
}

func (r *ReplicaSetReconcilerHelper) unfinishedMigrationRollback(ctx context.Context, stsName string) (bool, workflow.Status) {
	rs := r.resource
	lastSpec := r.deploymentState.LastAchievedSpec
	if lastSpec == nil {
		return false, workflow.OK()
	}
	sts, err := r.reconciler.client.GetStatefulSet(ctx, kube.ObjectKey(rs.Namespace, stsName))
	if errors.IsNotFound(err) {
		return false, workflow.OK()
	} else if err != nil {
		return false, workflow.Failed(err)
	}
	if !isUnfinishedMigrationRollback(lastSpec.GetSecurity(), rs.GetSecurity(), sts) {
		return false, workflow.OK()
	}

	r.log.Info("managedCertificate was removed before the migration finished: going back to the legacy certificates, updating the automation config before the pods")
	if err := certs.VerifyManagedPEMSecretsKeepLegacy(ctx, r.reconciler.SecretClient, rs.Namespace, stsName, rs.Name, rs.GetSecurity()); err != nil {
		return true, workflow.Failed(err)
	}
	return true, workflow.OK()
}

func (r *ReplicaSetReconcilerHelper) ensureReplicaSetPEMs(ctx context.Context, currentAgentAuthMode string) workflow.Status {
	rs := r.resource
	reconciler := r.reconciler
	log := r.log

	// When migrating to managed certificates from legacy TLS management, keep the legacy certificate files in the new -pem secrets,
	// so the restarted pods still have the files the automation config (old) names until it is updated.
	if lastSpec := r.deploymentState.LastAchievedSpec; lastSpec != nil && mdbv1.IsMigratingToManagedCertificate(lastSpec.GetSecurity(), rs.GetSecurity()) {
		// Refuse a migration that would change the subjects MongoDB uses to identify the deployment.
		if status := certs.VerifyMigrationSubjects(ctx, reconciler.client, rs, lastSpec.GetSecurity(), rs.Name, log); !status.IsOK() {
			return status
		}
		// Refuse a migration that would leave the CA the deployment trusts today out of the trust
		// bundle, which would make its members reject each other while they restart.
		if status := certs.VerifyMigrationTrustsLegacyCA(ctx, reconciler.client, rs, lastSpec.GetSecurity(), []string{rs.Name}, log); !status.IsOK() {
			return status
		}
		if err := certs.SeedManagedPEMSecretsFromLegacy(ctx, reconciler.SecretClient, rs.Namespace, rs.Name, rs.Name, lastSpec.GetSecurity(), rs.GetSecurity(), log); err != nil {
			return workflow.Failed(err)
		}
	}

	certConfigurator := certs.ReplicaSetX509CertConfigurator{MongoDB: rs, SecretClient: reconciler.SecretClient}
	status := reconciler.ensureX509SecretAndCheckTLSType(ctx, certConfigurator, currentAgentAuthMode, log)
	if !status.IsOK() {
		return status
	}

	return certs.EnsureSSLCertsForStatefulSet(ctx, reconciler.SecretClient, reconciler.SecretClient, *rs.Spec.Security, certs.ReplicaSetConfig(*rs), log)
}

func (r *ReplicaSetReconcilerHelper) reconcileStatefulSet(ctx context.Context, conn om.Connection, projectConfig mdbv1.ProjectConfig, deploymentOptions deploymentOptionsRS) workflow.Status {
	rs := r.resource
	reconciler := r.reconciler
	log := r.log
	if !rs.GetSecurity().IsManagedCertificateEnabled() {
		if status := r.ensureReplicaSetPEMs(ctx, deploymentOptions.currentAgentAuthMode); !status.IsOK() {
			return status
		}
	}

	// Build the replica set config
	rsConfig := r.buildStatefulSetOptions(conn, projectConfig, deploymentOptions)(*rs)
	sts := construct.DatabaseStatefulSetFromOptions(*rs, rsConfig, log)

	// A user StatefulSetSpec or pod template override is merged after construction and can silently bypass the handshake.
	if architectures.IsRunningStaticGAArchitecture(rs.Annotations, reconciler.defaultArchitecture) {
		if err := validateStaticGAStatefulSet(sts); err != nil {
			return workflow.Failed(err)
		}
	}

	// Handle PVC resize if needed
	if workflowStatus := r.handlePVCResize(ctx, &sts); !workflowStatus.IsOK() {
		return workflowStatus
	}

	// Create or update the StatefulSet in Kubernetes
	mutatedSts, err := create.DatabaseInKubernetes(ctx, reconciler.client, reconciler.SecretClient, *rs, sts, rsConfig, log)
	if err != nil {
		return workflow.Failed(xerrors.Errorf("failed to create/update (Kubernetes reconciliation phase): %w", err))
	}

	expectedGeneration := mutatedSts.GetGeneration()

	// With a future OnDelete strategy the agents only make the StatefulSet ready once they see the desired revision.
	if architectures.IsRunningStaticGAArchitecture(rs.Annotations, reconciler.defaultArchitecture) {
		if status := r.publishDesiredInfraRevision(ctx, conn, expectedGeneration); !status.IsOK() {
			return status
		}
		// Kubernetes never replaces the pods of an OnDelete StatefulSet, so the operator does it one at a time.
		if status := r.coordinateRestarts(ctx, conn, expectedGeneration); !status.IsOK() {
			return status
		}
	}

	// Check StatefulSet status
	if status := statefulset.GetStatefulSetStatus(ctx, rs.Namespace, rs.Name, expectedGeneration, reconciler.client); !status.IsOK() {
		return status
	}

	log.Info("Updated StatefulSet for replica set")
	return workflow.OK()
}

// validateStaticGAStatefulSet rejects a static-ga replica set StatefulSet whose agent would not take
// part in the operator's pod-by-pod replacement handshake.
func validateStaticGAStatefulSet(sts appsv1.StatefulSet) error {
	if sts.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType && construct.HasAgentInfraRevisionEnv(sts) {
		return nil
	}
	return xerrors.Errorf("static-ga replica set requires update strategy OnDelete and the agent env %s", util.InfraRevisionEnv)
}

// publishDesiredInfraRevision publishes the StatefulSet revision that the agents should converge to.
func (r *ReplicaSetReconcilerHelper) publishDesiredInfraRevision(ctx context.Context, conn om.Connection, expectedGeneration int64) workflow.Status {
	rs := r.resource

	revision, err := statefulset.GetUpdateRevision(ctx, rs.Namespace, rs.Name, &expectedGeneration, r.reconciler.client)
	if err != nil {
		return workflow.Failed(err)
	}
	if revision == "" {
		return workflow.Pending("StatefulSet %s revision is not available yet", rs.Name).WithRetry(3)
	}

	err = conn.ReadUpdateDeployment(ctx, func(d om.Deployment) error {
		processNames := slices.Collect(maps.Keys(getReplicaSetProcessIdsFromReplicaSets(rs.GetReplicaSetName(), d)))
		d.SetDesiredInfraRevisions(infraRevisionsFor(processNames, revision))
		return nil
	}, r.log)
	if err != nil {
		return workflow.Failed(err)
	}

	return workflow.OK()
}

func (r *ReplicaSetReconcilerHelper) handlePVCResize(ctx context.Context, sts *appsv1.StatefulSet) workflow.Status {
	workflowStatus := create.HandlePVCResize(ctx, r.reconciler.client, sts, r.log)
	if !workflowStatus.IsOK() {
		return workflowStatus
	}

	if workflow.ContainsPVCOption(workflowStatus.StatusOptions()) {
		if _, err := r.reconciler.updateStatus(ctx, r.resource, workflow.Pending(""), r.log, workflowStatus.StatusOptions()...); err != nil {
			return workflow.Failed(xerrors.Errorf("error updating status: %w", err))
		}
	}
	return workflow.OK()
}

// buildStatefulSetOptions creates the options needed for constructing the StatefulSet
func (r *ReplicaSetReconcilerHelper) buildStatefulSetOptions(conn om.Connection, projectConfig mdbv1.ProjectConfig, deploymentOptions deploymentOptionsRS) func(mdb mdbv1.MongoDB) construct.DatabaseStatefulSetOptions {
	rs := r.resource
	reconciler := r.reconciler

	var vaultConfig vault.VaultConfiguration
	vaultInjectsAgentAPIKey := false
	if reconciler.VaultClient != nil {
		vaultConfig = reconciler.VaultClient.VaultConfig
		vaultInjectsAgentAPIKey = true
	}

	var externalAgentVersion string
	if len(rs.Spec.GetExternalMembers()) > 0 {
		externalAgentVersion = deploymentOptions.externalAgentVersion
	}

	rsConfig := construct.ReplicaSetOptions(
		PodEnvVars(newPodVars(conn, projectConfig, rs.Spec.LogLevel)),
		WithVaultInjectedAgentAPIKey(vaultInjectsAgentAPIKey),
		CurrentAgentAuthMechanism(deploymentOptions.currentAgentAuthMode),
		CertificateHash(deploymentOptions.tlsCertHash),
		AgentCertHash(deploymentOptions.agentCertHash),
		InternalClusterHash(deploymentOptions.internalClusterCertHash),
		WithAgentCredentialHash(deploymentOptions.agentCredentialHash),
		PrometheusTLSCertHash(deploymentOptions.prometheusCertHash),
		ManagedServerCABundleHash(deploymentOptions.managedServerCABundleHash),
		ManagedClientCABundleHash(deploymentOptions.managedClientCABundleHash),
		WithVaultConfig(vaultConfig),
		WithLabels(rs.Labels),
		WithStsLabels(rs.GetOwnerLabels()),
		WithAdditionalMongodConfig(rs.Spec.GetAdditionalMongodConfig()),
		WithInitDatabaseNonStaticImage(images.ContainerImage(reconciler.imageUrls, util.InitDatabaseImageUrlEnv, reconciler.initDatabaseNonStaticImageVersion)),
		WithDatabaseNonStaticImage(images.ContainerImage(reconciler.imageUrls, util.NonStaticDatabaseEnterpriseImage, reconciler.databaseNonStaticImageVersion)),
		WithAgentImage(images.ContainerImage(reconciler.imageUrls, util.AgentImageUrlEnv, r.automationAgentVersion)),
		WithCustomAgentURL(reconciler.customAgentURL),
		WithMongodbImage(images.GetOfficialImage(reconciler.imageUrls, rs.Spec.Version, rs.GetAnnotations(), reconciler.defaultArchitecture, reconciler.defaultImageType)),
		WithAgentDebug(reconciler.agentDebug),
		WithAgentDebugImage(reconciler.agentDebugImage),
		WithMongodbProxyImage(reconciler.mongodbProxyImage),
		WithImagePullPolicy(reconciler.imagePullPolicy),
		WithDefaultArchitecture(reconciler.defaultArchitecture),
		WithExternalAgentVersion(externalAgentVersion),
		WithAgentCertPath(deploymentOptions.agentCertPath),
	)

	return rsConfig
}

// AddReplicaSetController creates a new MongoDbReplicaset Controller and adds it to the Manager. The Manager will set fields on the Controller
// and Start it when the Manager is Started.
func AddReplicaSetController(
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
	omMetrics OMMetricsMultiplexer,
	allowedIssuers certs.AllowedIssuers,
) error {
	// make sure cert-manager resources are registered and operator has authz to access them, before actually registering
	// watches or doing anything with cert-manager resources.
	certManagerReadiness := certs.CertManagerReady(ctx, kubernetesClient.NewClient(mgr.GetClient()), mgr.GetRESTMapper(), GetWatchedNamespace(), allowedIssuers)

	// Create a new controller
	reconciler := newReplicaSetReconciler(ctx, mgr.GetClient(), imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, forceEnterprise, enableClusterMongoDBRoles, agentDebug, agentDebugImage, mongodbProxyImage, imagePullPolicy, defaultArchitecture, defaultImageType, om.NewOpsManagerConnection, omMetrics, certManagerReadiness)
	c, err := controller.New(util.MongoDbReplicaSetController, mgr, controller.Options{Reconciler: reconciler, MaxConcurrentReconciles: env.ReadIntOrDefault(util.MaxConcurrentReconcilesEnv, 1)}) // nolint:forbidigo
	if err != nil {
		return err
	}

	// Watch for changes to primary resource MongoDbReplicaSet
	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &mdbv1.MongoDB{}, &handler.EnqueueRequestForObject{}, watch.PredicatesForMongoDB(mdbv1.ReplicaSet)))
	if err != nil {
		return err
	}

	err = c.Watch(source.Channel(OmUpdateChannel, &handler.EnqueueRequestForObject{}, source.WithPredicates[client.Object, reconcile.Request](watch.PredicatesForMongoDB(mdbv1.ReplicaSet))))
	if err != nil {
		return xerrors.Errorf("not able to setup OmUpdateChannel to listent to update events from OM: %s", err)
	}

	err = c.Watch(
		source.Kind[client.Object](mgr.GetCache(), &appsv1.StatefulSet{},
			handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &mdbv1.MongoDB{}, handler.OnlyControllerOwner()),
			watch.PredicatesForStatefulSet()))
	if err != nil {
		return err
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

	// Watch operator-owned cert-manager Certificates so a Ready-status transition
	// re-triggers reconcile of the owning MongoDB.
	if certManagerReadiness.Ready {
		if err := watch.MongoDBCertificates(mgr, c, mdbv1.ReplicaSet); err != nil {
			return err
		}
	} else {
		zap.S().Info("Operator is not configured to use cert-manager integration (either cert-manager CRDs are not installed or operator doesn't have appropriate authz). Operator managed certificate feature will not work.")
	}

	if enableClusterMongoDBRoles {
		err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &rolev1.ClusterMongoDBRole{},
			&watch.ResourcesHandler{ResourceType: watch.ClusterMongoDBRole, ResourceWatcher: reconciler.resourceWatcher}))
		if err != nil {
			return err
		}
	}

	// if vault secret backend is enabled watch for Vault secret change and trigger reconcile
	if vault.IsVaultSecretBackend() {
		eventChannel := make(chan event.GenericEvent)
		go vaultwatcher.WatchSecretChangeForMDB(ctx, zap.S(), eventChannel, reconciler.client, reconciler.VaultClient, mdbv1.ReplicaSet)

		err = c.Watch(source.Channel[client.Object](eventChannel, &handler.EnqueueRequestForObject{}))
		if err != nil {
			zap.S().Errorf("Failed to watch for vault secret changes: %w", err)
		}
	}

	// Watch for MongoDBSearch resources that reference ReplicaSet MongoDB resources
	// Only enqueue reconciliation requests for ReplicaSet resources, not Standalone or ShardedCluster
	kubeClient := mgr.GetClient()
	err = c.Watch(source.Kind(mgr.GetCache(), &searchv1.MongoDBSearch{},
		handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, search *searchv1.MongoDBSearch) []reconcile.Request {
			sourceRef := search.GetMongoDBResourceRef()
			if sourceRef == nil {
				return []reconcile.Request{}
			}
			// Fetch the MongoDB resource to check its ResourceType
			mdb := &mdbv1.MongoDB{}
			if err := kubeClient.Get(ctx, types.NamespacedName{Namespace: sourceRef.Namespace, Name: sourceRef.Name}, mdb); err != nil {
				// If we can't fetch the resource, don't enqueue (it might not exist or be a different type)
				return []reconcile.Request{}
			}
			// Only enqueue if this is a ReplicaSet resource
			if mdb.Spec.ResourceType != mdbv1.ReplicaSet {
				return []reconcile.Request{}
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: sourceRef.Namespace, Name: sourceRef.Name}}}
		})))
	if err != nil {
		return err
	}

	zap.S().Infof("Registered controller %s", util.MongoDbReplicaSetController)

	return nil
}

// updateOmDeploymentRs performs OM registration operation for the replicaset. So the changes will be finally propagated
// to automation agents in containers
func (r *ReplicaSetReconcilerHelper) updateOmDeploymentRs(ctx context.Context, conn om.Connection, membersNumberBefore int, tlsCertPath, internalClusterCertPath string, deploymentOptions deploymentOptionsRS, shouldMirrorKeyfileForMongot bool, isRecovering bool, waitForReadyState bool, skipAgentWaits bool) workflow.Status {
	rs := r.resource
	log := r.log
	reconciler := r.reconciler
	log.Debug("Entering UpdateOMDeployments")
	// Only "concrete" RS members should be observed
	// - if scaling down, let's observe only members that will remain after scale-down operation
	// - if scaling up, observe only current members, because new ones might not exist yet
	replicasTarget := scale.ReplicasThisReconciliation(rs)
	if waitForReadyState {
		if err := agents.WaitForRsAgentsToRegisterByResource(ctx, rs, util_int.Min(membersNumberBefore, replicasTarget), conn, log); err != nil && !isRecovering {
			return workflow.Failed(err)
		}
	}

	caFilePath, clusterCAFilePath := databaseCAPathsForHashes(rs.Spec.GetSecurity(), deploymentOptions.managedServerCABundleHash, deploymentOptions.managedClientCABundleHash)

	existingDeployment, err := conn.ReadDeployment(ctx)
	if err != nil {
		return workflow.Failed(err)
	}

	processIds := getReplicaSetProcessIdsFromReplicaSets(rs.GetReplicaSetName(), existingDeployment)

	replicaSet := replicaset.BuildFromMongoDBWithReplicas(reconciler.imageUrls[util.MongodbImageEnv], reconciler.forceEnterprise, rs, replicasTarget, rs.CalculateFeatureCompatibilityVersion(), tlsCertPath, reconciler.defaultArchitecture, processIds)
	processNames := replicaSet.GetProcessNames()

	// Inside the authentication update, skipAgentWaits works like isRecovering: agents that don't reach
	// goal state don't fail it, and the clusterFile path is always written, which here is the legacy path
	// anyway. Unlike isRecovering, errors still fail the reconcile.
	status, additionalReconciliationRequired := reconciler.updateOmAuthentication(ctx, conn, processNames, rs, deploymentOptions.agentCertPath, caFilePath, internalClusterCertPath, rs.Spec.GetDownloadBase(), isRecovering || skipAgentWaits, log)
	if !status.IsOK() && !isRecovering {
		return status
	}

	lastRsConfig, err := mdbv1.GetLastAdditionalMongodConfigByType(r.deploymentState.LastAchievedSpec, mdbv1.ReplicaSetConfig)
	if err != nil && !isRecovering {
		return workflow.Failed(err)
	}

	prometheusConfiguration := PrometheusConfiguration{
		prometheus:         rs.GetPrometheus(),
		conn:               conn,
		secretsClient:      reconciler.SecretClient,
		namespace:          rs.GetNamespace(),
		prometheusCertHash: deploymentOptions.prometheusCertHash,
	}

	// On a version change the AC is published before the StatefulSet, so this write can carry the old revision.
	// The agent waits (ChangeVersionKube) until publishDesiredInfraRevision publishes the new one later in this reconcile.
	var desiredInfraRevisions map[string]string
	if architectures.IsRunningStaticGAArchitecture(rs.Annotations, reconciler.defaultArchitecture) {
		revision, err := statefulset.GetUpdateRevision(ctx, rs.Namespace, rs.Name, nil, reconciler.client)
		if err != nil {
			// Best effort: a failed read only omits the field and must not block the AC push in any mode.
			log.Warnf("Failed to read StatefulSet %s/%s update revision: %s", rs.Namespace, rs.Name, err)
		}
		desiredInfraRevisions = infraRevisionsFor(processNames, revision)
	}

	err = conn.ReadUpdateDeployment(ctx,
		func(d om.Deployment) error {
			if len(rs.Spec.GetExternalMembers()) > 0 {
				deploymentOptions.externalAgentVersion, err = agentVersionManagement.GetAgentVersionFromOpsManager(ctx, conn)
				if err != nil {
					return err
				}
			}
			if shouldMirrorKeyfileForMongot {
				if err := r.mirrorKeyfileIntoSecretForMongot(ctx, d); err != nil {
					return err
				}
			}
			if err := ReconcileReplicaSetAC(ctx, d, rs.Spec.DbCommonSpec, lastRsConfig.ToMap(), rs.GetReplicaSetName(), replicaSet, rs.Spec.GetExternalMemberProcessNames(), caFilePath, clusterCAFilePath, internalClusterCertPath, &prometheusConfiguration, desiredInfraRevisions, log); err != nil {
				return err
			}
			return nil
		},
		log)

	if err != nil && !isRecovering {
		return workflow.Failed(err)
	}

	if rs.IsRoleAppDB() {
		if err := r.ensureAppDBRoleUser(ctx, rs, conn); err != nil {
			return workflow.Failed(err)
		}
		if err := r.ensureAppDBRoleKeyfile(ctx, rs, conn); err != nil {
			return workflow.Failed(err)
		}
	}

	if waitForReadyState {
		if err := om.WaitForReadyState(ctx, conn, processNames, isRecovering, log); err != nil {
			return workflow.Failed(err)
		}
	}

	reconcileResult, _ := ReconcileLogRotateSetting(ctx, conn, rs.Spec.Agent, log)
	if !reconcileResult.IsOK() {
		return reconcileResult
	}

	if additionalReconciliationRequired {
		return workflow.Pending("Performing multi stage reconciliation")
	}

	hostsBefore := getAllHostsForReplicas(rs, membersNumberBefore)
	hostsAfter := getAllHostsForReplicas(rs, scale.ReplicasThisReconciliation(rs))

	if err := host.CalculateDiffAndStopMonitoring(ctx, conn, hostsBefore, hostsAfter, log); err != nil && !isRecovering {
		return workflow.Failed(err)
	}

	if status := reconciler.ensureBackupConfigurationAndUpdateStatus(ctx, conn, rs, reconciler.SecretClient, log, 0); !status.IsOK() && !isRecovering {
		return status
	}

	log.Info("Updated Ops Manager for replica set")
	return workflow.OK()
}

// runConnectivityValidationDryRun launches (or polls) a connectivity-validator Kubernetes Job
// that checks whether all external MongoDB members in the current Ops Manager deployment are
// reachable from within the cluster. No StatefulSets or Ops Manager config are modified.
// The Job is built from the same StatefulSet spec (buildStatefulSetOptions + DatabaseStatefulSet)
// so it uses the same credentials volumes and mounts as the STS.
//
// The MongoDB resource phase stays PhaseConnectivityValidation for both in-progress and passed
// outcomes. The Migrating condition Reason is Validating while the dry-run annotation is set;
// NetworkConnectivityVerified on status.conditions carries ConnectivityCheckRunning or ConnectivityCheckPassed;
// while the Job runs, reason is NetworkConnectivityVerifiedReasonRunning ("Running").
// While the Job runs, reconciliation is requeued after 30s. When the Job reports a connectivity
// failure, the resource phase is Failed, it is requeued after 5 minutes. Earlier failures
// in this function (e.g. building StatefulSet options, agent certificate, or RunConnectivityJob
// returning Err) use workflow.Failed and requeue after 10s (failedStatus default).
func (r *ReplicaSetReconcilerHelper) runConnectivityValidationDryRun(ctx context.Context, conn om.Connection, projectConfig mdbv1.ProjectConfig, externalMemberProcessNames []mdbv1.ExternalMember, rs *mdbv1.MongoDB, deploymentOpts deploymentOptionsRS, operatorImage string, log *zap.SugaredLogger) (reconcile.Result, error) {
	rsConfig := r.buildStatefulSetOptions(conn, projectConfig, deploymentOpts)
	sts := construct.DatabaseStatefulSet(*rs, rsConfig, log)
	replicaSetName := rs.Spec.ReplicaSetNameOverride
	if replicaSetName == "" {
		replicaSetName = rs.Name
	}
	hostnamePorts := make([]string, 0, len(externalMemberProcessNames))
	for _, name := range externalMemberProcessNames {
		hostnamePorts = append(hostnamePorts, name.Hostname)
	}
	connectionString := fmt.Sprintf("mongodb://%s/?replicaSet=%s", strings.Join(hostnamePorts, ","), replicaSetName)

	subjectDN, dnStatus := r.reconciler.ensureAgentSubjectDN(ctx, rs, deploymentOpts.currentAgentAuthMode, log)
	if !dnStatus.IsOK() {
		return r.updateStatus(ctx, dnStatus, dnStatus.StatusOptions()...)
	}

	job := pkgMigration.BuildJobFromStatefulSet(rs, &sts, operatorImage, connectionString, hostnamePorts, deploymentOpts.currentAgentAuthMode, deploymentOpts.agentCertHash, subjectDN)

	dryRunStatus := r.reconciler.runConnectivityJob(ctx, job, log)
	return r.updateStatus(ctx, dryRunStatus, dryRunStatus.StatusOptions()...)
}

// ensureAppDBStatefulSetOwnership arbitrates ownership of the AppDB StatefulSet at the start of reconcile:
//   - absent: nothing to own - the MongoDB reconciler creates its own StatefulSet
//   - this MongoDB CR's owner label: proceed
//   - a foreign participant label: request reverse migration via util.AppDBReverseMigrationReadyAnnotation and wait
//   - ownerless with util.AppDBMigrationReadyAnnotation: reclaim - merge this CR's owner labels and write its ownerReference
//   - otherwise ownerless: block reconciliation until the ownership is resolved
func (r *ReplicaSetReconcilerHelper) ensureAppDBStatefulSetOwnership(ctx context.Context, mdb *mdbv1.MongoDB) workflow.Status {
	sts := appsv1.StatefulSet{}
	if err := r.reconciler.client.Get(ctx, kube.ObjectKey(mdb.Namespace, mdb.Name), &sts); err != nil {
		if errors.IsNotFound(err) {
			return workflow.OK() // No existing StatefulSet, nothing to detach - Fresh Start
		}
		return workflow.Failed(xerrors.Errorf("failed to fetch StatefulSet during ownership check: %w", err))
	}

	ownershipLabels := util.GetOwnershipLabels(sts.Labels)

	// backfills label for legacy StatefulSets that used the OwnerReference for handover
	if len(ownershipLabels) == 0 && statefulset.IsOwnedBy(&sts, mdb) {
		ownershipLabels[util.MongoDBResourceOwnerLabel] = mdb.GetName()
	}

	if validationStatus := r.validateAppDBForwardMigration(ctx, mdb, sts); !validationStatus.IsOK() {
		return validationStatus
	}

	// Forward Migration, reclaim the AppDB Statefulset
	if sts.Annotations[util.AppDBMigrationReadyAnnotation] == trueString {
		if len(ownershipLabels) == 0 {
			if err := r.reclaimAppDBStatefulsetOwnership(ctx, mdb, sts); err != nil {
				return workflow.Failed(err)
			}
			return workflow.OK()
		}

		if ownershipLabels[util.MongoDBResourceOwnerLabel] == mdb.GetName() {
			return workflow.OK()
		}

		return workflow.Pending("Cannot take ownership of the AppDB Statefulset: it has other owner")
	}

	// Reverse Migration, release the AppDB Statefulset
	if sts.Annotations[util.AppDBReverseMigrationReadyAnnotation] == trueString {
		if ownershipLabels[util.MongoDBResourceOwnerLabel] == mdb.GetName() {
			if err := r.releaseAppDBStatefulsetOwnership(ctx, sts); err != nil {
				return workflow.Failed(err)
			}
		}
		return workflow.Pending("This AppDB resource is under Reverse Migration to Ops Manager CR")
	}

	if ownershipLabels[util.MongoDBResourceOwnerLabel] != mdb.GetName() {
		return workflow.Pending("Cannot take ownership of the AppDB Statefulset: Configure spec.externalApplicationDatabaseRef under Ops Manager CR or delete this resource")
	}

	return workflow.OK()
}

const appDBForwardMigrationViolationFmt = "cannot change AppDB configuration during forward migration: %s"

// validateAppDBForwardMigration rejects spec changes that are unsafe to apply during
// AppDB forward migration.
//
// There is a window of time during which some spec changes are not safe to reconcile.
// The window runs from the start of forward migration until AppDBMigrationReadyAnnotation
// becomes true, at which point this controller replaces the StatefulSet spec with the
// enterprise form.
//
// Changes are unsafe during this window because, for some configurations, they could
// create a situation where two mutually incompatible populations of pods are running
// during the rolling update. Transitioning cluster-visible settings (TLS, CA, members)
// from state A to state Z normally goes through intermediate states (A -> N1 -> N2 ->
// ... -> Z); a population spanning two neighbouring states (e.g. A and N1) is fine, but
// a population made up of both A and Z pods is not.
//
// In normal operation we handle this in the operator (see e.g. publishAutomationConfigFirst),
// which has enough visibility to sequence the transition safely. But before
// AppDBMigrationReadyAnnotation is true, the AppDB pods run headless agents that read
// the automation config from a locally mounted file and never poll Ops Manager. Since
// they never poll, the operator has no way to roll a cluster-visible config change out
// pod-by-pod without creating an incompatible mixed population mid-rollout. The handover
// must therefore be config-identical; changes apply once the migration completes.
func (r *ReplicaSetReconcilerHelper) validateAppDBForwardMigration(ctx context.Context, mdb *mdbv1.MongoDB, sts appsv1.StatefulSet) workflow.Status {
	if sts.Annotations[util.AppDBMigrationReadyAnnotation] != trueString {
		return workflow.OK()
	}

	if wasTLSSecretMounted(ctx, r.reconciler.SecretClient, sts, *mdb, r.log) {
		if !mdb.Spec.Security.IsTLSEnabled() {
			return workflow.Invalid(appDBForwardMigrationViolationFmt, "spec.security.tls.enabled must remain true")
		}
		if caVolume, err := getVolumeFromStatefulSet(sts, tls.ConfigMapVolumeCAName); err == nil && specCAConfigMapName(mdb.Name, mdb.GetSecurity()) != caVolume.ConfigMap.Name {
			return workflow.Invalid(appDBForwardMigrationViolationFmt, fmt.Sprintf("spec.security.tls.ca must reference ConfigMap %q", caVolume.ConfigMap.Name))
		}
	}

	if sts.Spec.Replicas != nil && mdb.Spec.Members != int(*sts.Spec.Replicas) {
		return workflow.Invalid(appDBForwardMigrationViolationFmt, fmt.Sprintf("spec.members must remain %d", *sts.Spec.Replicas))
	}

	return workflow.OK()
}

func specCAConfigMapName(resourceName string, security *mdbv1.Security) string {
	if security.IsManagedCertificateEnabled() {
		return certs.ManagedServerCABundleConfigMapName(resourceName)
	}
	if security == nil || security.TLSConfig == nil {
		return ""
	}

	return security.TLSConfig.CA
}

func (r *ReplicaSetReconcilerHelper) reclaimAppDBStatefulsetOwnership(ctx context.Context, mdb *mdbv1.MongoDB, sts appsv1.StatefulSet) error {
	sts.Labels = merge.StringToStringMap(sts.Labels, mdb.GetOwnerLabels())
	sts.OwnerReferences = mdb.OwnerReferenceForMemberCluster()
	delete(sts.Annotations, util.AppDBReverseMigrationReadyAnnotation)
	if err := r.reconciler.client.Update(ctx, &sts); err != nil {
		return xerrors.Errorf("failed to reclaim StatefulSet %s: %w", sts.GetName(), err)
	}

	return nil
}

func (r *ReplicaSetReconcilerHelper) releaseAppDBStatefulsetOwnership(ctx context.Context, sts appsv1.StatefulSet) error {
	delete(sts.Labels, util.MongoDBResourceOwnerLabel)
	sts.OwnerReferences = nil
	if err := r.reconciler.client.Update(ctx, &sts); err != nil {
		return xerrors.Errorf("failed to strip OwnerReferences from StatefulSet %s: %w", sts.GetName(), err)
	}

	return nil
}

func (r *ReplicaSetReconcilerHelper) ensureAppDBRoleUser(ctx context.Context, mdb *mdbv1.MongoDB, conn om.Connection) error {
	if mdb.Spec.Role != mdbv1.RoleAppDB {
		return nil
	}

	secretName := omv1.OpsManagerUserPasswordSecretName(mdb.Name)
	secretObjectKey := kube.ObjectKey(mdb.Namespace, secretName)

	password, err := secret.ReadKey(ctx, r.reconciler.SecretClient, util.OpsManagerPasswordKey, secretObjectKey)
	if err != nil && !secret.SecretNotExist(err) {
		return xerrors.Errorf("failed to read password secret %s: %w", secretName, err)
	}
	if password == "" {
		password, err = generate.RandomFixedLengthStringOfSize(20)
		if err != nil {
			return xerrors.Errorf("failed to generate password: %w", err)
		}

		newSecret := secret.Builder().
			SetName(secretName).
			SetNamespace(mdb.Namespace).
			SetField(util.OpsManagerPasswordKey, password).
			SetOwnerReferences(kube.BaseOwnerReference(mdb)).
			Build()

		if err := secret.CreateOrUpdate(ctx, r.reconciler.SecretClient, newSecret); err != nil {
			return xerrors.Errorf("failed to create/update password secret: %w", err)
		}
	}

	// Inject the mongodb-ops-manager user into OM's automation config via read-modify-write.
	return conn.ReadUpdateAutomationConfig(ctx, func(ac *om.AutomationConfig) error {
		omUser := om.MongoDBUser{
			Username:                   util.OpsManagerMongoDBUserName,
			Database:                   util.DefaultUserDatabase,
			Roles:                      []*om.Role{},
			AuthenticationRestrictions: []string{},
			Mechanisms:                 []string{},
		}
		for _, r := range omv1.AppDBUserRoles {
			omUser.AddRole(&om.Role{Role: r.Name, Database: r.Database})
		}
		if _, err := authentication.ConfigureScramCredentials(&omUser, password, ac); err != nil {
			return xerrors.Errorf("error generating SCRAM credentials for %s: %w", util.OpsManagerMongoDBUserName, err)
		}
		ac.Auth.EnsureUser(omUser)
		return nil
	}, r.log)
}

func (r *ReplicaSetReconcilerHelper) ensureAppDBRoleKeyfile(ctx context.Context, mdb *mdbv1.MongoDB, conn om.Connection) error {
	if mdb.Spec.Role != mdbv1.RoleAppDB {
		return nil
	}

	secretName := fmt.Sprintf("%s-keyfile", mdb.Name)
	secretObjectKey := kube.ObjectKey(mdb.Namespace, secretName)

	sharedKey, err := secret.ReadKey(ctx, r.reconciler.SecretClient, constants.AgentKeyfileKey, secretObjectKey)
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
	}, r.log); err != nil {
		return err
	}

	if sharedKey == "" {
		newSecret := secret.Builder().
			SetName(secretName).
			SetNamespace(mdb.Namespace).
			SetField(constants.AgentKeyfileKey, projectKey).
			SetOwnerReferences(kube.BaseOwnerReference(mdb)).
			Build()
		if err := secret.CreateOrUpdate(ctx, r.reconciler.SecretClient, newSecret); err != nil {
			return xerrors.Errorf("failed to create/update keyfile secret: %w", err)
		}
	}
	return nil
}

// claimAppDBRoleSecrets claims ownership of the shared user and keyfile secrets for an AppDB-role CR.
// It tolerates secrets that don't exist yet (they will be created by ensureAppDBRoleUser/Keyfile later).
func (r *ReplicaSetReconcilerHelper) claimAppDBRoleSecrets(ctx context.Context, mdb *mdbv1.MongoDB) error {
	passwordSecretName := omv1.OpsManagerUserPasswordSecretName(mdb.Name)
	keyfileSecretName := fmt.Sprintf("%s-keyfile", mdb.Name)

	for _, name := range []string{passwordSecretName, keyfileSecretName} {
		if err := r.claimSecretForCR(ctx, mdb, name); err != nil {
			return xerrors.Errorf("failed to claim secret %s: %w", name, err)
		}
	}
	return nil
}

// claimSecretForCR sets this CR's OwnerReference on a shared handover secret it did not create.
func (r *ReplicaSetReconcilerHelper) claimSecretForCR(ctx context.Context, mdb *mdbv1.MongoDB, name string) error {
	s := corev1.Secret{}
	if err := r.reconciler.client.Get(ctx, kube.ObjectKey(mdb.Namespace, name), &s); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return xerrors.Errorf("failed to fetch secret %s while claiming ownership: %w", name, err)
	}
	for _, ref := range s.OwnerReferences {
		if ref.UID == mdb.UID {
			return nil
		}
	}
	s.OwnerReferences = kube.BaseOwnerReference(mdb)
	if err := r.reconciler.client.Update(ctx, &s); err != nil {
		return xerrors.Errorf("failed to claim secret %s: %w", name, err)
	}
	return nil
}

func (r *ReplicaSetReconcilerHelper) OnDelete(ctx context.Context, obj runtime.Object, log *zap.SugaredLogger) error {
	rs := obj.(*mdbv1.MongoDB)

	// AppDB-role CR deletion is a reverse-migration handover, not a deprovision: the project
	// is left stale and the user is responsible for cleaning it up after migration.
	if !rs.IsRoleAppDB() {
		if err := r.cleanOpsManagerState(ctx, rs, log); err != nil {
			return err
		}

		if err := r.reconciler.deleteManagedCertificateObjects(ctx, rs, log); err != nil {
			return err
		}
	}

	r.reconciler.resourceWatcher.RemoveDependentWatchedResources(rs.ObjectKey())

	return nil
}

func (r *ReplicaSetReconcilerHelper) cleanOpsManagerState(ctx context.Context, rs *mdbv1.MongoDB, log *zap.SugaredLogger) error {
	conn, err := connection.PrepareCleanupConnection(ctx, r.reconciler.client, r.reconciler.SecretClient, rs, r.reconciler.omConnectionFactory, log)
	if err != nil {
		return err
	}
	if conn == nil {
		log.Debugf("Skipping Ops Manager cleanup for %s: no connection", rs.Name)
		return nil
	}

	log.Infow("Removing replica set from Ops Manager", "config", rs.Spec)

	// A resource that still declares externalMembers is mid-migration from VMs: the replica set in
	// Ops Manager is partly made of processes the operator does not own. Removing it from the
	// automation config, or deregistering its hosts, would tear down the still-running VM deployment.
	// Deleting the CR is therefore a rollback of the migration: leave OM state alone and only clear
	// the project's feature controls, since the project is no longer operator-managed.
	if len(rs.Spec.GetExternalMembers()) > 0 {
		log.Infow("Resource has external members, skipping Ops Manager cleanup on deletion",
			"externalMembers", len(rs.Spec.GetExternalMembers()))
		log.Infow("Clear feature control for group", "groupID", conn.GroupID())
		if result := controlledfeature.ClearFeatureControls(ctx, conn, conn.OpsManagerVersion(), log); !result.IsOK() {
			result.Log(log)
			log.Warnf("Failed to clear feature control from group: %s", conn.GroupID())
		}
		return nil
	}

	processNames := make([]string, 0)
	err = conn.ReadUpdateDeployment(ctx,
		func(d om.Deployment) error {
			processNames = d.GetProcessNames(om.ReplicaSet{}, rs.Name)

			if e := d.RemoveReplicaSetByName(rs.Name, log); e != nil {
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

	keepBackup := rs.Spec.Backup != nil && !rs.Spec.Backup.AutoTerminateOnDeletion

	if err := om.WaitForReadyState(ctx, conn, processNames, false, log); err != nil {
		errs = stdErrors.Join(errs, xerrors.Errorf("failed to wait for ready state. Continuing with cleanup: %w", err))
	}

	if rs.Spec.Backup != nil && rs.Spec.Backup.AutoTerminateOnDeletion {
		if err := backup.StopBackupIfEnabled(ctx, conn, conn, rs.Name, backup.ReplicaSetType, log); err != nil {
			errs = stdErrors.Join(errs, xerrors.Errorf("failed to stop backup. Continuing with cleanup: %w", err))
		}
	}

	// During deletion, calculate the maximum number of hosts that could possibly exist to ensure complete cleanup.
	// Reading from Status here is appropriate since this is outside the reconciliation loop.
	hostsToRemove, _ := dns.GetDNSNames(rs.Name, rs.ServiceName(), rs.Namespace, rs.Spec.GetClusterDomain(), util.MaxInt(rs.Status.Members, rs.Spec.Members), rs.Spec.GetExternalDomain())
	log.Infow("Stop monitoring removed hosts in Ops Manager", "removedHosts", hostsToRemove)
	maxRemainingHosts := 0
	if keepBackup {
		maxRemainingHosts = 1
	}
	if err := host.StopMonitoring(ctx, conn, hostsToRemove, maxRemainingHosts, log); err != nil {
		// StopMonitoring may fail with 401 if hosts are already removed or auth is misconfigured.
		errs = stdErrors.Join(errs, xerrors.Errorf("failed to stop monitoring for hosts %v. Continuing with cleanup: %w", hostsToRemove, err))
	}

	if err := r.reconciler.clearProjectAuthenticationSettings(ctx, conn, rs, processNames, log); err != nil {
		errs = stdErrors.Join(errs, xerrors.Errorf("failed to clear project authentication settings. Continuing with cleanup: %w", err))
	}

	log.Infow("Clear feature control for group: %s", "groupID", conn.GroupID())
	if result := controlledfeature.ClearFeatureControls(ctx, conn, conn.OpsManagerVersion(), log); !result.IsOK() {
		result.Log(log)
		log.Warnf("Failed to clear feature control from group: %s", conn.GroupID())
	}

	if errs != nil {
		log.Warnf("Replica set cleanup from Ops Manager completed with errors")
	} else {
		log.Info("Removed replica set from Ops Manager!")
	}
	return errs
}

// OnDelete cleans up Ops Manager state for a deleted resource.
func (r *ReconcileMongoDbReplicaSet) OnDelete(ctx context.Context, obj runtime.Object, log *zap.SugaredLogger) error {
	rs := obj.(*mdbv1.MongoDB)
	r.ReleaseOtelExporter(rs.Status.Link, log)
	if rs.IsReconciliationDisabled() {
		log.Infof("MongoDB %s/%s OnDelete skipped due to %s annotation",
			rs.Namespace, rs.Name, util.DisableReconciliationAnnotation)
		return nil
	}
	helper, err := r.newReconcilerHelper(ctx, rs, log)
	if err != nil {
		return err
	}
	return helper.OnDelete(ctx, rs, log)
}

func getAllHostsForReplicas(rs *mdbv1.MongoDB, membersCount int) []string {
	hostnames, _ := dns.GetDNSNames(rs.Name, rs.ServiceName(), rs.Namespace, rs.Spec.GetClusterDomain(), membersCount, rs.Spec.DbCommonSpec.GetExternalDomain())
	return hostnames
}

func (r *ReplicaSetReconcilerHelper) applySearchOverrides(ctx context.Context) (bool, error) {
	rs := r.resource
	log := r.log

	search, err := r.lookupCorrespondingSearchResource(ctx)
	if err != nil {
		return false, err
	}

	if search == nil {
		log.Debugf("No MongoDBSearch resource found, skipping search overrides")
		return false, nil
	}

	log.Infof("Applying search overrides from MongoDBSearch %s", search.NamespacedName())

	if rs.Spec.AdditionalMongodConfig == nil {
		rs.Spec.AdditionalMongodConfig = mdbv1.NewEmptyAdditionalMongodConfig()
	}
	searchClusterIndex := searchcontroller.ResolveSingleClusterIndex(search)
	searchMongodConfig := searchcontroller.GetMongodConfigParameters(search, rs.Spec.GetClusterDomain(), searchClusterIndex)
	rs.Spec.AdditionalMongodConfig.AddOption("setParameter", searchMongodConfig["setParameter"])

	return true, nil
}

func (r *ReplicaSetReconcilerHelper) mirrorKeyfileIntoSecretForMongot(ctx context.Context, d om.Deployment) error {
	rs := r.resource
	reconciler := r.reconciler
	log := r.log

	keyfileContents := maputil.ReadMapValueAsString(d, "auth", "key")
	keyfileSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%s", rs.Name, searchcontroller.MongotKeyfileFilename), Namespace: rs.Namespace}}

	log.Infof("Mirroring the replicaset %s's keyfile into the secret %s", rs.ObjectKey(), kube.ObjectKeyFromApiObject(keyfileSecret))

	_, err := controllerutil.CreateOrUpdate(ctx, reconciler.client, keyfileSecret, func() error {
		keyfileSecret.StringData = map[string]string{searchcontroller.MongotKeyfileFilename: keyfileContents}
		return controllerutil.SetOwnerReference(rs, keyfileSecret, reconciler.client.Scheme())
	})
	if err != nil {
		return xerrors.Errorf("failed to mirror the replicaset's keyfile into a secret: %w", err)
	}
	return nil
}

func (r *ReplicaSetReconcilerHelper) lookupCorrespondingSearchResource(ctx context.Context) (*searchv1.MongoDBSearch, error) {
	rs := r.resource
	reconciler := r.reconciler

	var search *searchv1.MongoDBSearch
	searchList := &searchv1.MongoDBSearchList{}
	if err := reconciler.client.List(ctx, searchList, &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(searchv1.MongoDBSearchIndexFieldName, rs.GetNamespace()+"/"+rs.GetName()),
	}); err != nil {
		return nil, xerrors.Errorf("Failed to list MongoDBSearch resources referred in the MongoDB resource %s/%s. err : %v", rs.Namespace, rs.Name, err)
	}

	if len(searchList.Items) == 0 {
		return nil, nil
	}

	if len(searchList.Items) > 1 {
		return nil, xerrors.Errorf("Found multiple MongoDBSearch resources referred in sharded cluster %s/%s", rs.Namespace, rs.Name)
	}

	// this validates that there is exactly one MongoDBSearch pointing to this resource,
	// and that this resource passes search validations. If either fails, proceed without a search target
	// for the mongod automation config.
	if len(searchList.Items) == 1 {
		searchSource := searchcontroller.NewEnterpriseResourceSearchSource(rs)
		searchCandidate := &searchList.Items[0]
		if searchSource.Validate() == nil {
			if err := searchcontroller.ValidateSearchSourceAuth(searchCandidate, searchSource); err != nil {
				zap.S().Warnf("MongoDBSearch %s source auth check failed: %v", searchCandidate.NamespacedName(), err)
			} else {
				search = searchCandidate
			}
		}
	}
	return search, nil
}
