package operator

import (
	"context"
	"fmt"
	"maps"

	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	stdErrors "errors"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	rolev1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/role"
	mdbstatus "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/deployment"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/host"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/agents"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connection"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/controlledfeature"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/create"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/pem"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/project"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/agentVersionManagement"
	"github.com/mongodb/mongodb-kubernetes/pkg/featuregate"
	"github.com/mongodb/mongodb-kubernetes/pkg/images"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/annotations"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault/vaultwatcher"
)

// AddStandaloneController creates a new MongoDbStandalone Controller and adds it to the Manager. The Manager will set fields on the Controller
// and Start it when the Manager is Started.
func AddStandaloneController(ctx context.Context, mgr manager.Manager, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, forceEnterprise bool, clusterMongoDBRolesGate *featuregate.ClusterMongoDBRolesGate, memberClustersProvider *multicluster.Provider, clusterIdentity string, agentDebug bool, agentDebugImage string, mongodbProxyImage string, imagePullPolicy corev1.PullPolicy, defaultArchitecture architectures.DefaultArchitecture, defaultImageType architectures.ImageType, propagateProxyEnv bool, omMetrics OMMetricsMultiplexer, maxConcurrentReconciles int) error {
	// Create a new controller
	reconciler := newStandaloneReconciler(ctx, mgr.GetClient(), imageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion, forceEnterprise, clusterMongoDBRolesGate, memberClustersProvider, clusterIdentity, agentDebug, agentDebugImage, mongodbProxyImage, imagePullPolicy, defaultArchitecture, defaultImageType, propagateProxyEnv, om.NewOpsManagerConnection, omMetrics)
	c, err := controller.New(util.MongoDbStandaloneController, mgr, controller.Options{Reconciler: reconciler, MaxConcurrentReconciles: maxConcurrentReconciles})
	if err != nil {
		return err
	}

	// watch for changes to standalone MongoDB resources
	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &mdbv1.MongoDB{}, &handler.EnqueueRequestForObject{}, watch.PredicatesForMongoDB(mdbv1.Standalone)))
	if err != nil {
		return err
	}

	err = c.Watch(
		source.Channel(OmUpdateChannel,
			&handler.EnqueueRequestForObject{},
			source.WithPredicates[client.Object, reconcile.Request](watch.PredicatesForMongoDB(mdbv1.Standalone)),
		))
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

	reconciler.clusterMongoDBRolesWatch = watch.NewLazyWatch(c, &rolev1.ClusterMongoDBRole{},
		&watch.ResourcesHandler{ResourceType: watch.ClusterMongoDBRole, ResourceWatcher: reconciler.resourceWatcher})

	// if vault secret backend is enabled watch for Vault secret change and trigger reconcile
	if vault.IsVaultSecretBackend() {
		eventChannel := make(chan event.GenericEvent)
		go vaultwatcher.WatchSecretChangeForMDB(ctx, zap.S(), eventChannel, reconciler.client, reconciler.VaultClient, mdbv1.Standalone)

		err = c.Watch(
			source.Channel[client.Object](eventChannel,
				&handler.EnqueueRequestForObject{},
			))
		if err != nil {
			zap.S().Errorf("Failed to watch for vault secret changes: %w", err)
		}
	}
	zap.S().Infof("Registered controller %s", util.MongoDbStandaloneController)

	return nil
}

func newStandaloneReconciler(ctx context.Context, kubeClient client.Client, imageUrls images.ImageUrls, initDatabaseNonStaticImageVersion, databaseNonStaticImageVersion string, forceEnterprise bool, clusterMongoDBRolesGate *featuregate.ClusterMongoDBRolesGate, memberClustersProvider *multicluster.Provider, clusterIdentity string, agentDebug bool, agentDebugImage string, mongodbProxyImage string, imagePullPolicy corev1.PullPolicy, defaultArchitecture architectures.DefaultArchitecture, defaultImageType architectures.ImageType, propagateProxyEnv bool, omFunc om.ConnectionFactory, omMetrics OMMetricsMultiplexer) *ReconcileMongoDbStandalone {
	return &ReconcileMongoDbStandalone{
		ReconcileCommonController: NewReconcileCommonController(ctx, kubeClient, omMetrics, WithMemberClusters(memberClustersProvider, clusterIdentity), WithClusterMongoDBRolesGate(clusterMongoDBRolesGate)),
		omConnectionFactory:       omFunc,
		imageUrls:                 imageUrls,
		forceEnterprise:           forceEnterprise,

		initDatabaseNonStaticImageVersion: initDatabaseNonStaticImageVersion,
		databaseNonStaticImageVersion:     databaseNonStaticImageVersion,

		agentDebug:          agentDebug,
		agentDebugImage:     agentDebugImage,
		mongodbProxyImage:   mongodbProxyImage,
		imagePullPolicy:     imagePullPolicy,
		defaultArchitecture: defaultArchitecture,
		defaultImageType:    defaultImageType,
		propagateProxyEnv:   propagateProxyEnv,
	}
}

// ReconcileMongoDbStandalone reconciles a MongoDbStandalone object
type ReconcileMongoDbStandalone struct {
	*ReconcileCommonController
	omConnectionFactory om.ConnectionFactory
	imageUrls           images.ImageUrls
	forceEnterprise     bool

	initDatabaseNonStaticImageVersion string
	databaseNonStaticImageVersion     string

	agentDebug          bool
	agentDebugImage     string
	mongodbProxyImage   string
	imagePullPolicy     corev1.PullPolicy
	defaultArchitecture architectures.DefaultArchitecture
	defaultImageType    architectures.ImageType
	propagateProxyEnv   bool
}

func (r *ReconcileMongoDbStandalone) Reconcile(ctx context.Context, request reconcile.Request) (res reconcile.Result, e error) {
	log := zap.S().With("Standalone", request.NamespacedName)
	s := &mdbv1.MongoDB{}

	if reconcileResult, err := r.prepareResourceForReconciliation(ctx, request, s, log); err != nil {
		if errors.IsNotFound(err) {
			return workflow.Invalid("Object for reconciliation not found").ReconcileResult()
		}
		return reconcileResult, err
	}

	if !s.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, s, util.MongoDBFinalizer, r, log)
	}

	log.Warn(mdbv1.StandaloneDeprecationMessage)

	if err := s.ProcessValidationsOnReconcile(nil); err != nil {
		return r.updateStatus(ctx, s, workflow.Invalid("%s", err.Error()), log)
	}
	if err := architectures.ValidateDatabaseImageType(s.GetAnnotations(), r.defaultArchitecture, r.defaultImageType); err != nil {
		return r.updateStatus(ctx, s, workflow.Invalid("%s", err.Error()), log)
	}
	if warning := databaseContainerImageTypeAnnotationWarning(s.GetAnnotations(), r.defaultArchitecture); warning != "" {
		log.Warn(warning)
		s.AddWarningIfNotExists(mdbstatus.Warning(warning))
	}

	log.Info("-> Standalone.Reconcile")
	log.Infow("Standalone.Spec", "spec", s.Spec)
	log.Infow("Standalone.Status", "status", s.Status)

	projectConfig, credsConfig, err := project.ReadConfigAndCredentials(ctx, r.client, r.SecretClient, s, log)
	if err != nil {
		return r.updateStatus(ctx, s, workflow.Failed(err), log)
	}
	if err := r.ensureFinalizer(ctx, s, util.MongoDBFinalizer, log); err != nil {
		return r.updateStatus(ctx, s, workflow.Failed(err), log)
	}

	conn, agentAPIKey, err := connection.PrepareOpsManagerConnection(ctx, r.SecretClient, projectConfig, credsConfig, r.omConnectionFactory, s.Namespace, true, log)
	if err != nil {
		return r.updateStatus(ctx, s, workflow.Failed(xerrors.Errorf("Failed to prepare Ops Manager connection: %w", err)), log)
	}

	if !architectures.IsRunningStaticArchitecture(s.Annotations, r.defaultArchitecture) {
		agents.UpgradeIfNeeded(ctx, s, conn)
	}

	r.SetupCommonWatchers(s, nil, nil, s.Name)
	r.resourceWatcher.AddWatchedResourceIfNotAdded(mdbv1.AgentAPIKeySecretName(conn.GroupID()), s.Namespace, watch.Secret, s.ObjectKey())

	reconcileResult := checkIfHasExcessProcesses(ctx, conn, s.Name, nil, log)
	if !reconcileResult.IsOK() {
		return r.updateStatus(ctx, s, reconcileResult, log)
	}
	r.EnsureOtelExporterForDeployment(conn, agentAPIKey, s.Status.Link, s, log)

	if status := controlledfeature.EnsureFeatureControls(ctx, *s, conn, conn.OpsManagerVersion(), log); !status.IsOK() {
		return r.updateStatus(ctx, s, status, log)
	}

	// cannot have a non-tls deployment in an x509 environment
	// TODO move to webhook validations
	security := s.Spec.Security
	if security.Authentication.IsX509Enabled() && !security.IsTLSEnabled() {
		return r.updateStatus(ctx, s, workflow.Invalid("cannot have a non-tls deployment when x509 authentication is enabled"), log)
	}

	currentAgentAuthMode, err := conn.GetAgentAuthMode(ctx)
	if err != nil {
		return r.updateStatus(ctx, s, workflow.Failed(err), log)
	}

	podVars := newPodVars(conn, projectConfig, s.Spec.LogLevel)

	if status := validateMongoDBResource(ctx, s, conn); !status.IsOK() {
		return r.updateStatus(ctx, s, status, log)
	}

	if status := certs.EnsureSSLCertsForStatefulSet(ctx, r.SecretClient, r.SecretClient, *s.Spec.Security, certs.StandaloneConfig(*s), log); !status.IsOK() {
		return r.updateStatus(ctx, s, status, log)
	}

	// TODO separate PR
	certConfigurator := certs.StandaloneX509CertConfigurator{MongoDB: s, SecretClient: r.SecretClient}
	if status := r.ensureX509SecretAndCheckTLSType(ctx, certConfigurator, currentAgentAuthMode, log); !status.IsOK() {
		return r.updateStatus(ctx, s, status, log)
	}

	previousRoles, err := s.GetLastConfiguredRoles()
	if err != nil {
		return r.updateStatus(ctx, s, workflow.Failed(xerrors.Errorf("Failed to get last configured roles: %w", err)), log)
	}

	if status := r.ensureRoles(ctx, s.Spec.DbCommonSpec, conn, kube.ObjectKeyFromApiObject(s), previousRoles, log); !status.IsOK() {
		return r.updateStatus(ctx, s, status, log)
	}

	var vaultConfig vault.VaultConfiguration
	if r.VaultClient != nil {
		vaultConfig = r.VaultClient.VaultConfig
	}
	standaloneCertSecretName := certs.StandaloneConfig(*s).CertSecretName

	var databaseSecretPath string
	vaultInjectsAgentAPIKey := false
	if r.VaultClient != nil {
		databaseSecretPath = r.VaultClient.DatabaseSecretPath()
		vaultInjectsAgentAPIKey = true
	}

	agentCertSecretName := s.GetSecurity().AgentClientCertificateSecretName(s.Name)
	agentCertHash, agentCertPath := r.agentCertHashAndPath(ctx, log, s.Namespace, agentCertSecretName, databaseSecretPath)

	var automationAgentVersion string
	if architectures.IsRunningStaticArchitecture(s.Annotations, r.defaultArchitecture) {
		// In case the Agent *is* overridden, its version will be merged into the StatefulSet. The merging process
		// happens after creating the StatefulSet definition.
		if !s.IsAgentImageOverridden() {
			automationAgentVersion, err = r.getAgentVersion(ctx, conn, conn.OpsManagerVersion().VersionString, false, log)
			if err != nil {
				log.Errorf("Impossible to get agent version, please override the agent image by providing a pod template")
				status := workflow.Failed(xerrors.Errorf("Failed to get agent version: %w", err))
				return r.updateStatus(ctx, s, status, log)
			}
		}
	}

	var externalAgentVersion string
	if len(s.Spec.GetExternalMembers()) > 0 {
		externalAgentVersion, err = agentVersionManagement.GetAgentVersionFromOpsManager(ctx, conn)
		if err != nil {
			status := workflow.Failed(xerrors.Errorf("Failed to retrieve agent version from Ops Manager: %w", err))
			return r.updateStatus(ctx, s, status, log)
		}
	}

	credentialHash, err := create.AgentCredentialHash(ctx, r.SecretClient, s.Namespace, construct.DatabaseAgentSettingsSource(*s), podVars.BaseURL, podVars.ProjectID)
	if err != nil {
		return r.updateStatus(ctx, s, create.AgentCredentialStatus(err, "Failed to prepare StatefulSet"), log)
	}

	standaloneOptsFunc := construct.StandaloneOptions(
		CertificateHash(pem.ReadHashFromSecret(ctx, r.SecretClient, s.Namespace, standaloneCertSecretName, databaseSecretPath, log)),
		AgentCertHash(agentCertHash),
		WithAgentCredentialHash(credentialHash),
		WithAgentCertPath(agentCertPath),
		CurrentAgentAuthMechanism(currentAgentAuthMode),
		PodEnvVars(podVars),
		WithVaultInjectedAgentAPIKey(vaultInjectsAgentAPIKey),
		WithVaultConfig(vaultConfig),
		WithAdditionalMongodConfig(s.Spec.GetAdditionalMongodConfig()),
		WithInitDatabaseNonStaticImage(images.ContainerImage(r.imageUrls, util.InitDatabaseImageUrlEnv, r.initDatabaseNonStaticImageVersion)),
		WithDatabaseNonStaticImage(images.ContainerImage(r.imageUrls, util.NonStaticDatabaseEnterpriseImage, r.databaseNonStaticImageVersion)),
		WithAgentImage(images.ContainerImage(r.imageUrls, util.AgentImageUrlEnv, automationAgentVersion)),
		WithCustomAgentURL(r.customAgentURL),

		WithMongodbImage(images.GetOfficialImage(r.imageUrls, s.Spec.Version, s.GetAnnotations(), r.defaultArchitecture, r.defaultImageType)),
		WithAgentDebug(r.agentDebug),
		WithAgentDebugImage(r.agentDebugImage),
		WithMongodbProxyImage(r.mongodbProxyImage),
		WithImagePullPolicy(r.imagePullPolicy),
		WithDefaultArchitecture(r.defaultArchitecture),
		WithExternalAgentVersion(externalAgentVersion),
		WithProxyEnvPropagation(r.propagateProxyEnv),
	)

	standaloneOpts := standaloneOptsFunc(*s)
	sts := construct.DatabaseStatefulSetFromOptions(*s, standaloneOpts, log)

	workflowStatus := create.HandlePVCResize(ctx, r.client, &sts, log)
	if !workflowStatus.IsOK() {
		return r.updateStatus(ctx, s, workflowStatus, log)
	}

	lastSpec, err := s.GetLastSpec()
	if err != nil {
		lastSpec = &mdbv1.MongoDbSpec{}
	}

	status := workflow.RunInGivenOrder(publishAutomationConfigFirst(ctx, r.client, *s, lastSpec, standaloneOpts, r.defaultArchitecture, log),
		func() workflow.Status {
			return r.updateOmDeployment(ctx, conn, s, sts, false, agentCertPath, log).OnErrorPrepend("Failed to create/update (Ops Manager reconciliation phase):")
		},
		func() workflow.Status {
			mutatedSts, err := create.DatabaseInKubernetes(ctx, r.client, r.SecretClient, *s, sts, standaloneOpts, log)
			if err != nil {
				return workflow.Failed(xerrors.Errorf("Failed to create/update (Kubernetes reconciliation phase): %w", err))
			}

			expectedGeneration := mutatedSts.GetGeneration()
			if status := statefulset.GetStatefulSetStatus(ctx, sts.Namespace, sts.Name, expectedGeneration, r.client); !status.IsOK() {
				return status
			}

			log.Info("Updated StatefulSet for standalone")
			return workflow.OK()
		})

	if !status.IsOK() {
		return r.updateStatus(ctx, s, status, log)
	}

	annotationsToAdd, err := getAnnotationsForResource(s)
	if err != nil {
		return r.updateStatus(ctx, s, workflow.Failed(err), log)
	}

	if vault.IsVaultSecretBackend() {
		secrets := s.GetSecretsMountedIntoDBPod(conn.GroupID())
		vaultMap := make(map[string]string)
		for _, secret := range secrets {
			path := fmt.Sprintf("%s/%s/%s", r.VaultClient.DatabaseSecretMetadataPath(), s.Namespace, secret)
			vaultMap = merge.StringToStringMap(vaultMap, r.VaultClient.GetSecretAnnotation(path))
		}
		path := fmt.Sprintf("%s/%s/%s", r.VaultClient.OperatorScretMetadataPath(), s.Namespace, s.Spec.Credentials)
		vaultMap = merge.StringToStringMap(vaultMap, r.VaultClient.GetSecretAnnotation(path))
		maps.Copy(annotationsToAdd, vaultMap)
	}

	roleAnnotation, _, err := r.getRoleAnnotation(ctx, s.Spec.DbCommonSpec, kube.ObjectKeyFromApiObject(s))
	if err != nil {
		return r.updateStatus(ctx, s, workflow.Failed(err), log)
	}
	maps.Copy(annotationsToAdd, roleAnnotation)

	if err := annotations.SetAnnotations(ctx, s, annotationsToAdd, r.client); err != nil {
		return r.updateStatus(ctx, s, workflow.Failed(err), log)
	}

	log.Infof("Finished reconciliation for MongoDbStandalone! %s", completionMessage(conn.BaseURL(), conn.GroupID()))
	return r.updateStatus(ctx, s, status, log, mdbstatus.NewBaseUrlOption(deployment.Link(conn.BaseURL(), conn.GroupID())), mdbstatus.NewProjectIdOption(conn.GroupID()))
}

func (r *ReconcileMongoDbStandalone) updateOmDeployment(ctx context.Context, conn om.Connection, s *mdbv1.MongoDB, set appsv1.StatefulSet, isRecovering bool, agentCertPath string, log *zap.SugaredLogger) workflow.Status {
	if err := agents.WaitForRsAgentsToRegister(ctx, set, 0, s.Spec.GetClusterDomain(), conn, log, s); err != nil {
		return workflow.Failed(err)
	}

	// TODO standalone PR
	status, additionalReconciliationRequired := r.updateOmAuthentication(ctx, conn, []string{set.Name}, s, agentCertPath, "", "", util.DefaultPvcMmsMountPath, isRecovering, log)
	if !status.IsOK() {
		return status
	}

	standaloneOmObject := createProcess(r.imageUrls[util.MongodbImageEnv], r.forceEnterprise, util.DatabaseContainerName, s, r.defaultArchitecture)
	err := conn.ReadUpdateDeployment(ctx,
		func(d om.Deployment) error {
			excessProcesses := d.GetNumberOfExcessProcesses(s.Name, nil)
			if excessProcesses > 0 {
				return xerrors.Errorf("cannot have more than 1 MongoDB Cluster per project (see https://docs.mongodb.com/kubernetes-operator/stable/tutorial/migrate-to-single-resource/)")
			}

			lastStandaloneConfig, err := s.GetLastAdditionalMongodConfigByType(mdbv1.StandaloneConfig)
			if err != nil {
				return err
			}

			d.MergeStandalone(standaloneOmObject, s.Spec.AdditionalMongodConfig.ToMap(), lastStandaloneConfig.ToMap(), nil)
			caFilePath := s.Spec.GetSecurity().GetTLSCAFilePath(util.CAFilePathInContainer)
			d.ConfigureMonitoringAndBackup(log, s.Spec.GetSecurity().IsTLSEnabled(), caFilePath)
			d.ConfigureTLS(s.Spec.GetSecurity(), caFilePath, "")
			return nil
		},
		log)
	if err != nil {
		return workflow.Failed(err)
	}

	if err := om.WaitForReadyState(ctx, conn, []string{set.Name}, isRecovering, log); err != nil {
		return workflow.Failed(err)
	}

	if additionalReconciliationRequired {
		return workflow.Pending("Performing multi stage reconciliation")
	}

	log.Info("Updated Ops Manager for standalone")
	return workflow.OK()
}

// OnDelete cleans up Ops Manager state for a deleted resource.
func (r *ReconcileMongoDbStandalone) OnDelete(ctx context.Context, obj runtime.Object, log *zap.SugaredLogger) error {
	s := obj.(*mdbv1.MongoDB)
	r.ReleaseOtelExporter(s.Status.Link, log)

	log.Infow("Removing standalone from Ops Manager", "config", s.Spec)

	conn, err := connection.PrepareCleanupConnection(ctx, r.client, r.SecretClient, s, r.omConnectionFactory, log)
	if err != nil {
		return err
	}
	if conn == nil {
		log.Debugf("Skipping Ops Manager cleanup for %s: no connection", s.Name)
		return nil
	}

	processNames := make([]string, 0)
	err = conn.ReadUpdateDeployment(ctx,
		func(d om.Deployment) error {
			processNames = d.GetProcessNames(om.Standalone{}, s.Name)

			if e := d.RemoveProcessByName(s.Name, log); e != nil {
				log.Warnf("Failed to remove standalone from automation config: %s", e)
			}
			return nil
		},
		log)
	if err != nil {
		return xerrors.Errorf("failed to update Ops Manager automation config: %w", err)
	}

	// Collect errors during cleanup but continue with all cleanup steps.
	// This ensures we attempt all cleanup operations even if some fail.
	var errs error

	if err := om.WaitForReadyState(ctx, conn, processNames, false, log); err != nil {
		errs = stdErrors.Join(errs, xerrors.Errorf("failed to wait for ready state. Continuing with cleanup: %w", err))
	}

	hostsToRemove := []string{s.StandaloneHostname()}
	log.Infow("Stop monitoring removed hosts", "removedHosts", hostsToRemove)
	if err := host.StopMonitoring(ctx, conn, hostsToRemove, 0, log); err != nil {
		// StopMonitoring may fail with 401 if hosts are already removed or auth is misconfigured.
		errs = stdErrors.Join(errs, xerrors.Errorf("failed to stop monitoring for hosts %v. Continuing with cleanup: %w", hostsToRemove, err))
	}

	if err := r.clearProjectAuthenticationSettings(ctx, conn, s, processNames, log); err != nil {
		errs = stdErrors.Join(errs, xerrors.Errorf("failed to clear project authentication settings. Continuing with cleanup: %w", err))
	}

	if err := r.deleteManagedCertificateObjects(ctx, s, log); err != nil {
		errs = stdErrors.Join(errs, err)
	}

	r.resourceWatcher.RemoveDependentWatchedResources(s.ObjectKey())

	log.Infow("Clear feature control for group: %s", "groupID", conn.GroupID())
	if result := controlledfeature.ClearFeatureControls(ctx, conn, conn.OpsManagerVersion(), log); !result.IsOK() {
		result.Log(log)
		log.Warnf("Failed to clear feature control from group: %s", conn.GroupID())
	}

	if errs != nil {
		log.Warnf("Standalone cleanup from Ops Manager completed with errors")
	} else {
		log.Info("Removed standalone from Ops Manager!")
	}
	return errs
}

func createProcess(mongoDBImage string, forceEnterprise bool, containerName string, s *mdbv1.MongoDB, defaultArchitecture architectures.DefaultArchitecture) om.Process {
	process := om.NewMongodProcess(s.Name, s.StandaloneHostname(), mongoDBImage, forceEnterprise, s.Spec.GetAdditionalMongodConfig(), s.GetSpec(), "", s.Annotations, s.CalculateFeatureCompatibilityVersion(), defaultArchitecture)
	return process
}
