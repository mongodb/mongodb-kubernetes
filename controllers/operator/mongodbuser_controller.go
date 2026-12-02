package operator

import (
	"context"
	"encoding/json"
	"time"

	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	mdbstatus "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	userv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/user"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/authentication"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connection"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstring"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/project"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/secrets"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/annotations"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/secret"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/stringutil"
)

// MongoDBUserMongoDBResourceRefIndex is a field-indexer key registered on
// MongoDBUser. It maps each user to "<namespace>/<name>" of its referenced
// MongoDB or MongoDBMultiCluster, so MDB-CR change events can enqueue all
// users that reference the changed resource.
const MongoDBUserMongoDBResourceRefIndex = "mongodbuser-for-mongodbresourceref-index"

func mdbUserIndexBuilder(rawObj client.Object) []string {
	user := rawObj.(*userv1.MongoDBUser)
	if user.Spec.MongoDBResourceRef.Name == "" {
		return nil
	}
	ns := user.Spec.MongoDBResourceRef.Namespace
	if ns == "" {
		ns = user.Namespace
	}
	return []string{ns + "/" + user.Spec.MongoDBResourceRef.Name}
}

// enqueueUsersForMongoDBRef returns reconcile requests for every
// MongoDBUser whose MongoDBResourceRef points to ns/name.
func enqueueUsersForMongoDBRef(ctx context.Context, c client.Client, ns, name string) []reconcile.Request {
	userList := &userv1.MongoDBUserList{}
	if err := c.List(ctx, userList, &client.ListOptions{
		FieldSelector: fields.OneTermEqualSelector(MongoDBUserMongoDBResourceRefIndex, ns+"/"+name),
	}); err != nil {
		zap.S().Errorf("Error listing MongoDBUser resources for MongoDB source '%s/%s': %w", ns, name, err)
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(userList.Items))
	for _, u := range userList.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: u.Namespace, Name: u.Name}})
	}
	return reqs
}

type MongoDBUserReconciler struct {
	*ReconcileCommonController
	omConnectionFactory    om.ConnectionFactory
	memberClustersProvider *multicluster.Provider
	backupEnableDelay      time.Duration
}

func newMongoDBUserReconciler(ctx context.Context, kubeClient client.Client, omFunc om.ConnectionFactory, memberClustersProvider *multicluster.Provider, backupEnableDelay time.Duration) *MongoDBUserReconciler {
	return &MongoDBUserReconciler{
		ReconcileCommonController: NewReconcileCommonController(ctx, kubeClient, nil),
		omConnectionFactory:       omFunc,
		memberClustersProvider:    memberClustersProvider,
		backupEnableDelay:         backupEnableDelay,
	}
}

// memberClusterSecretClients derives the per-cluster secret clients from a
// reconcile-scoped snapshot of the provider's entries. Never stored on the
// reconciler: the shared instance must not be mutated per reconcile.
func (r *MongoDBUserReconciler) memberClusterSecretClients(memberClusterEntries map[string]multicluster.Entry) map[string]secrets.SecretClient {
	secretClientsMap := make(map[string]secrets.SecretClient, len(memberClusterEntries))
	for k, v := range memberClusterEntries {
		secretClientsMap[k] = secrets.SecretClient{
			VaultClient: nil,
			KubeClient:  kubernetesClient.NewClient(v.Client),
		}
	}
	return secretClientsMap
}

func (r *MongoDBUserReconciler) getUser(ctx context.Context, request reconcile.Request, log *zap.SugaredLogger) (*userv1.MongoDBUser, error) {
	user := &userv1.MongoDBUser{}
	if _, err := r.GetResource(ctx, request, user, log); err != nil {
		return nil, err
	}

	// if database isn't specified default to the admin database, the recommended
	// place for creating non-$external users
	if user.Spec.Database == "" {
		user.Spec.Database = "admin"
	}

	return user, nil
}

// Use MongoDBResourceRef namespace if specified, otherwise default to user's namespace.
func getMongoDBObjectKey(user userv1.MongoDBUser) client.ObjectKey {
	mongoDBResourceNamespace := user.Namespace
	if user.Spec.MongoDBResourceRef.Namespace != "" {
		mongoDBResourceNamespace = user.Spec.MongoDBResourceRef.Namespace
	}
	return kube.ObjectKey(mongoDBResourceNamespace, user.Spec.MongoDBResourceRef.Name)
}

// getMongoDB return a MongoDB deployment of type Single or Multi cluster based on the clusterType passed
func (r *MongoDBUserReconciler) getMongoDB(ctx context.Context, user userv1.MongoDBUser) (project.Reader, error) {
	name := getMongoDBObjectKey(user)

	// Try the single cluster resource
	mdb := &mdbv1.MongoDB{}
	if err := r.client.Get(ctx, name, mdb); err == nil {
		return mdb, nil
	}

	// Try the multi-cluster next
	mdbm := &mdbmulti.MongoDBMultiCluster{}
	err := r.client.Get(ctx, name, mdbm)
	return mdbm, err
}

// getMongoDBConnectionBuilder returns an object that can construct a MongoDB Connection String on itself.
func (r *MongoDBUserReconciler) getMongoDBConnectionBuilder(ctx context.Context, user userv1.MongoDBUser, memberClusterEntries map[string]multicluster.Entry) (connectionstring.ConnectionStringBuilder, error) {
	name := getMongoDBObjectKey(user)

	// Try single cluster, sharded single/multi-cluster resource
	mdb := &mdbv1.MongoDB{}
	if err := r.client.Get(ctx, name, mdb); err == nil {
		var hostnames []string
		if mdb.IsShardedCluster() {
			hostnames, err = r.getShardedClusterHostnames(ctx, mdb, memberClusterEntries)
			if err != nil {
				return nil, xerrors.Errorf("failed to get hostnames for sharded cluster: %w", err)
			}
		} else if mdb.IsReplicaSet() {
			hostnames = mdb.GetRSHostnamesAndPorts()
		}

		extHostnames := mdb.GetExternalMembersHostnames()
		hostnames = append(hostnames, extHostnames...)

		builder := mdbv1.NewMongoDBConnectionStringBuilder(*mdb, hostnames)
		return builder, nil
	}

	// Try the multi-cluster next
	mdbm := &mdbmulti.MongoDBMultiCluster{}
	err := r.client.Get(ctx, name, mdbm)
	return mdbm, err
}

func (r *MongoDBUserReconciler) getShardedClusterHostnames(ctx context.Context, mdb *mdbv1.MongoDB, memberClusterEntries map[string]multicluster.Entry) ([]string, error) {
	l := zap.S().With("MongoDBUser", mdb.Name)
	rh, err := NewReadOnlyClusterReconcilerHelper(ctx, r.ReconcileCommonController, mdb, memberClusterEntries, l, r.backupEnableDelay)
	if err != nil {
		return nil, err
	}

	hostnames := rh.GetAllMongosHostnames()
	return hostnames, nil
}

// +kubebuilder:rbac:groups=mongodb.com,resources={mongodbusers,mongodbusers/status,mongodbusers/finalizers},verbs=*,namespace=placeholder

// Reconciles a mongodbusers.mongodb.com Custom resource.
func (r *MongoDBUserReconciler) Reconcile(ctx context.Context, request reconcile.Request) (res reconcile.Result, e error) {
	log := zap.S().With("MongoDBUser", request.NamespacedName)
	log.Info("-> MongoDBUser.Reconcile")

	user, err := r.getUser(ctx, request, log)
	if err != nil {
		log.Warnf("error getting user %s", err)
		return reconcile.Result{RequeueAfter: time.Second * util.RetryTimeSec}, nil
	}

	// Snapshot the member-cluster registry once: this whole reconcile works on a single
	// membership view.
	memberClusterEntries := r.memberClustersProvider.Entries()

	log.Infow("MongoDBUser.Spec", "spec", user.Spec)
	var mdb project.Reader

	if user.Spec.MongoDBResourceRef.Name != "" {
		if mdb, err = r.getMongoDB(ctx, *user); err != nil {
			log.Warnf("Couldn't fetch MongoDB Single/Multi Cluster Resource with name: %s, namespace: %s, err: %s",
				user.Spec.MongoDBResourceRef.Name, user.Spec.MongoDBResourceRef.Namespace, err)

			if controllerutil.ContainsFinalizer(user, util.UserFinalizer) {
				controllerutil.RemoveFinalizer(user, util.UserFinalizer)
				if err := r.client.Update(ctx, user); err != nil {
					return r.updateStatus(ctx, user, workflow.Failed(xerrors.Errorf("Failed to update the user with the removed finalizer: %w", err)), log)
				}
				return r.updateStatus(ctx, user, workflow.Pending("Finalizer will be removed. MongoDB resource not found"), log)
			}

			return r.updateStatus(ctx, user, workflow.Pending("%s", err.Error()), log)
		}
	} else {
		log.Warn("MongoDB reference not specified. Using deprecated project field.")
	}

	// this can happen when a user has registered a configmap as watched resource
	// but the user gets deleted. Reconciliation happens to this user even though it is deleted.
	// TODO: unregister config map upon MongoDBUser deletion
	if user.Namespace == "" && user.Name == "" {
		// stop reconciliation
		return workflow.Invalid("User or namespace is empty or nil").ReconcileResult()
	}

	projectConfig, credsConfig, err := project.ReadConfigAndCredentials(ctx, r.client, r.SecretClient, mdb, log)
	if err != nil {
		return r.updateStatus(ctx, user, workflow.Failed(err), log)
	}

	conn, _, err := connection.PrepareOpsManagerConnection(ctx, r.SecretClient, projectConfig, credsConfig, r.omConnectionFactory, user.Namespace, false, log)
	if err != nil {
		return r.updateStatus(ctx, user, workflow.Failed(xerrors.Errorf("Failed to prepare Ops Manager connection: %w", err)), log)
	}

	if err = r.updateConnectionStringSecret(ctx, *user, memberClusterEntries, log); err != nil {
		return r.updateStatus(ctx, user, workflow.Failed(err), log)
	}

	if !user.DeletionTimestamp.IsZero() {
		log.Info("MongoDBUser is being deleted")

		if controllerutil.ContainsFinalizer(user, util.UserFinalizer) {
			return r.preDeletionCleanup(ctx, user, conn, memberClusterEntries, log)
		}
	}

	if err := r.ensureFinalizer(ctx, user, log); err != nil {
		return r.updateStatus(ctx, user, workflow.Failed(xerrors.Errorf("Failed to add finalizer: %w", err)), log)
	}

	if user.Spec.ClientCertificate != nil {
		if status := r.ensureClientCertificate(ctx, user, mdb); !status.IsOK() {
			return r.updateStatus(ctx, user, status, log)
		}
	}

	if user.Spec.Database == authentication.ExternalDB {
		return r.handleExternalAuthUser(ctx, user, conn, log)
	} else {
		return r.handleScramShaUser(ctx, user, conn, log)
	}
}

func (r *MongoDBUserReconciler) delete(ctx context.Context, obj any, log *zap.SugaredLogger) error {
	user := obj.(*userv1.MongoDBUser)

	mdb, err := r.getMongoDB(ctx, *user)
	if err != nil {
		return err
	}

	projectConfig, credsConfig, err := project.ReadConfigAndCredentials(ctx, r.client, r.SecretClient, mdb, log)
	if err != nil {
		return err
	}

	_, _, err = connection.PrepareOpsManagerConnection(ctx, r.SecretClient, projectConfig, credsConfig, r.omConnectionFactory, user.Namespace, false, log)
	if err != nil {
		log.Errorf("Failed to prepare Ops Manager connection: %s", err)
		return err
	}

	r.resourceWatcher.RemoveAllDependentWatchedResources(user.Namespace, kube.ObjectKeyFromApiObject(user))

	return nil
}

func (r *MongoDBUserReconciler) updateConnectionStringSecret(ctx context.Context, user userv1.MongoDBUser, memberClusterEntries map[string]multicluster.Entry, log *zap.SugaredLogger) error {
	var err error
	var password string

	if user.Spec.Database != authentication.ExternalDB {
		password, err = user.GetPassword(ctx, r.SecretClient)
		if err != nil {
			log.Debug("User does not have a configured password.")
		}
	}

	connectionBuilder, err := r.getMongoDBConnectionBuilder(ctx, user, memberClusterEntries)
	if err != nil {
		return err
	}

	secretName := user.GetConnectionStringSecretName()
	existingSecret, err := r.client.GetSecret(ctx, types.NamespacedName{Name: secretName, Namespace: user.Namespace})
	if err != nil && !apiErrors.IsNotFound(err) {
		return err
	}
	if err == nil {
		existingController := metav1.GetControllerOf(&existingSecret)
		if existingController == nil || existingController.UID != user.UID {
			return xerrors.Errorf("connection string secret %s already exists and is not managed by the operator", secretName)
		}
	}

	mongoAuthUserURI := connectionBuilder.BuildConnectionString(user.GetUsername(), password, user.Spec.ConnectionStringDatabase, connectionstring.SchemeMongoDB, map[string]string{"authSource": user.Spec.Database})
	mongoAuthUserSRVURI := connectionBuilder.BuildConnectionString(user.GetUsername(), password, user.Spec.ConnectionStringDatabase, connectionstring.SchemeMongoDBSRV, map[string]string{"authSource": user.Spec.Database})

	secretBuilder := secret.Builder().
		SetName(secretName).
		SetNamespace(user.Namespace).
		SetField("connectionString.standard", mongoAuthUserURI).
		SetField("connectionString.standardSrv", mongoAuthUserSRVURI).
		SetField("username", user.GetUsername())

	// External users have no password, so the key is left out rather than written empty.
	if user.Spec.Database != authentication.ExternalDB {
		secretBuilder.SetField("password", password)
	}

	memberClusterSecret := secretBuilder.Build()

	for _, c := range r.memberClusterSecretClients(memberClusterEntries) {
		err = secret.CreateOrUpdate(ctx, c, memberClusterSecret)
		if err != nil {
			return err
		}
	}

	centralClusterSecret := memberClusterSecret
	if err := controllerutil.SetControllerReference(&user, &centralClusterSecret, r.client.Scheme()); err != nil {
		return err
	}
	return secret.CreateOrUpdate(ctx, r.SecretClient, centralClusterSecret)
}

func AddMongoDBUserController(ctx context.Context, mgr manager.Manager, memberClustersProvider *multicluster.Provider, backupEnableDelay time.Duration, maxConcurrentReconciles int) error {
	reconciler := newMongoDBUserReconciler(ctx, mgr.GetClient(), om.NewOpsManagerConnection, memberClustersProvider, backupEnableDelay)

	if err := mgr.GetFieldIndexer().IndexField(ctx, &userv1.MongoDBUser{}, MongoDBUserMongoDBResourceRefIndex, mdbUserIndexBuilder); err != nil {
		return err
	}

	c, err := controller.New(util.MongoDbUserController, mgr, controller.Options{Reconciler: reconciler, MaxConcurrentReconciles: maxConcurrentReconciles})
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

	// watch for changes to MongoDBUser resources
	eventHandler := MongoDBUserEventHandler{reconciler: reconciler}
	err = c.Watch(source.Kind[client.Object](mgr.GetCache(), &userv1.MongoDBUser{}, &eventHandler, watch.PredicatesForUser()))
	if err != nil {
		return err
	}

	// MongoDB CR changes (members scale, externalMembers edits) → re-render
	// the connection string secret of every user that references it.
	err = c.Watch(source.Kind(mgr.GetCache(), &mdbv1.MongoDB{},
		handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, mdb *mdbv1.MongoDB) []reconcile.Request {
			return enqueueUsersForMongoDBRef(ctx, mgr.GetClient(), mdb.Namespace, mdb.Name)
		})))
	if err != nil {
		return err
	}

	// MongoDBMultiCluster CR changes (member scale across clusters) → same.
	err = c.Watch(source.Kind(mgr.GetCache(), &mdbmulti.MongoDBMultiCluster{},
		handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, mdbm *mdbmulti.MongoDBMultiCluster) []reconcile.Request {
			return enqueueUsersForMongoDBRef(ctx, mgr.GetClient(), mdbm.Namespace, mdbm.Name)
		})))
	if err != nil {
		return err
	}

	// The user controller holds no per-cluster watches, but expanding to a new member cluster
	// must reconcile existing users whose MongoDB resource spans that cluster.
	clusterAddedEvents := make(chan event.GenericEvent)
	if err = c.Watch(source.Channel[client.Object](clusterAddedEvents, &handler.EnqueueRequestForObject{})); err != nil {
		return err
	}
	memberClustersProvider.RegisterHooks(ctx, multicluster.Hooks{
		OnAdd: func(ctx context.Context, clusterName string, _ multicluster.Entry) {
			if err := multicluster.EnqueueAll(ctx, reconciler.client, &userv1.MongoDBUserList{}, clusterAddedEvents); err != nil {
				zap.S().Errorf("failed to enqueue MongoDBUser resources on member cluster %s add: %s", clusterName, err)
			}
		},
	})

	zap.S().Infof("Registered controller %s", util.MongoDbUserController)
	return nil
}

// toOmUser converts a MongoDBUser into an AC user. Pass an empty password for
// external-auth users. needsFollowUp is true when the imported-user path was taken
// and the caller must requeue for OM to finalise creds from initPwd.
func toOmUser(mdbUser *userv1.MongoDBUser, password string, ac *om.AutomationConfig) (om.MongoDBUser, bool, error) {
	spec := mdbUser.Spec
	user := om.MongoDBUser{
		Database:                   spec.Database,
		Username:                   mdbUser.GetUsername(),
		Roles:                      []*om.Role{},
		AuthenticationRestrictions: []string{},
		Mechanisms:                 []string{},
	}

	needsFollowUp := false
	if spec.Database != authentication.ExternalDB {
		followUp, err := authentication.ConfigureScramCredentials(&user, password, ac)
		if err != nil {
			return om.MongoDBUser{}, false, xerrors.Errorf("error generating SCRAM credentials: %w", err)
		}
		needsFollowUp = followUp
	}

	for _, r := range spec.Roles {
		user.AddRole(&om.Role{Role: r.RoleName, Database: r.Database})
	}
	return user, needsFollowUp, nil
}

func (r *MongoDBUserReconciler) handleScramShaUser(ctx context.Context, user *userv1.MongoDBUser, conn om.Connection, log *zap.SugaredLogger) (res reconcile.Result, e error) {
	// watch the password secret in order to trigger reconciliation if the
	// password is updated
	if user.Spec.PasswordSecretKeyRef.Name != "" {
		r.resourceWatcher.AddWatchedResourceIfNotAdded(
			user.Spec.PasswordSecretKeyRef.Name,
			user.Namespace,
			watch.Secret,
			kube.ObjectKeyFromApiObject(user),
		)
	}

	shouldRetry := false
	needsFollowUp := false
	err := conn.ReadUpdateAutomationConfig(ctx, func(ac *om.AutomationConfig) error {
		if ac.Auth.Disabled ||
			(!stringutil.ContainsAny(ac.Auth.DeploymentAuthMechanisms, util.AutomationConfigScramSha256Option, util.AutomationConfigScramSha1Option)) {
			shouldRetry = true
			return xerrors.Errorf("scram Sha has not yet been configured")
		}

		password, err := user.GetPassword(ctx, r.SecretClient)
		if err != nil {
			return err
		}

		auth := ac.Auth
		if user.ChangedIdentifier() {
			auth.RemoveUser(user.Status.Username, user.Status.Database)
		}

		desiredUser, followUp, err := toOmUser(user, password, ac)
		if err != nil {
			return err
		}
		needsFollowUp = followUp

		auth.EnsureUser(desiredUser)
		return nil
	}, log)
	if err != nil {
		if shouldRetry {
			return r.updateStatus(ctx, user, workflow.Pending("%s", err.Error()).WithRetry(10), log)
		}
		return r.updateStatus(ctx, user, workflow.Failed(xerrors.Errorf("error updating user %w", err)), log)
	}

	// initPwd was written; requeue so the next reconcile picks up the creds
	// OM derives from it. Stays Pending until OM processes initPwd.
	if needsFollowUp {
		log.Info("initPwd synced for imported user, requeuing to finalize mechanisms and credentials")
		return r.updateStatus(ctx, user, workflow.Pending("finalizing mechanisms after initPwd sync").WithRetry(10), log)
	}

	// Before we update the MongoDBUser's status to Updated,
	// we need to wait for the cluster to be in a ready state
	// to ensure that the user has been created successfully and is usable.
	if err := waitForReadyState(ctx, conn, log); err != nil {
		return r.updateStatus(ctx, user, workflow.Pending("error waiting for ready state: %s", err.Error()).WithRetry(10), log)
	}

	annotationsToAdd, err := getAnnotationsForUserResource(user)
	if err != nil {
		return r.updateStatus(ctx, user, workflow.Failed(err), log)
	}

	if err := annotations.SetAnnotations(ctx, user, annotationsToAdd, r.client); err != nil {
		return r.updateStatus(ctx, user, workflow.Failed(err), log)
	}

	log.Infof("Finished reconciliation for MongoDBUser!")
	return r.updateStatus(ctx, user, workflow.OK(), log, mdbstatus.NewProjectIdOption(conn.GroupID()), mdbstatus.NewUsernameOption(user.GetUsername()))
}

// ensureClientCertificate issues the x509 client certificate of a user with spec.clientCertificate,
// owned by the user so it is deleted with it, and reports in the status where an application finds
// what it needs to connect.
func (r *MongoDBUserReconciler) ensureClientCertificate(ctx context.Context, user *userv1.MongoDBUser, mdb project.Reader) workflow.Status {
	dbResource, ok := mdb.(certs.CertificateOwner)
	if !ok || user.Spec.MongoDBResourceRef.Name == "" {
		return workflow.Invalid("spec.clientCertificate needs spec.mongodbResourceRef to reference a MongoDB or MongoDBMultiCluster resource")
	}
	// The operator's Issuers are namespaced, so the certificate has to live next to the database.
	if dbResource.GetNamespace() != user.Namespace {
		return workflow.Invalid("spec.clientCertificate needs the user to be in the same namespace as mongo db (%s) (%s)", dbResource.GetName(), dbResource.GetNamespace())
	}

	clientCert, err := certs.ClientCertificate(dbResource, user)
	if err != nil {
		return workflow.Invalid("%s", err.Error())
	}

	ownerRefs := []metav1.OwnerReference{*metav1.NewControllerRef(user, apiv1.SchemeGroupVersion.WithKind("MongoDBUser"))}
	if status := certs.EnsureClientCertificate(ctx, r.client, clientCert, ownerRefs); !status.IsOK() {
		return status
	}
	user.Status.ClientCertificate = &userv1.ClientCertificateStatus{
		SecretName:            user.ClientCertificateSecretName(),
		ServerCAConfigMapName: certs.ManagedServerCABundleConfigMapName(dbResource.GetName()),
	}
	return workflow.OK()
}

func (r *MongoDBUserReconciler) handleExternalAuthUser(ctx context.Context, user *userv1.MongoDBUser, conn om.Connection, log *zap.SugaredLogger) (reconcile.Result, error) {
	shouldRetry := false
	updateFunction := func(ac *om.AutomationConfig) error {
		if !externalAuthMechanismsAvailable(ac.Auth.DeploymentAuthMechanisms) {
			shouldRetry = true
			return xerrors.Errorf("no external authentication mechanisms (LDAP or x509) have been configured")
		}

		desiredUser, _, err := toOmUser(user, "", ac)
		if err != nil {
			return xerrors.Errorf("error updating user %w", err)
		}

		auth := ac.Auth
		if user.ChangedIdentifier() {
			auth.RemoveUser(user.Status.Username, user.Status.Database)
		}

		auth.EnsureUser(desiredUser)
		return nil
	}

	err := conn.ReadUpdateAutomationConfig(ctx, updateFunction, log)
	if err != nil {
		if shouldRetry {
			return r.updateStatus(ctx, user, workflow.Pending("%s", err.Error()).WithRetry(10), log)
		}
		return r.updateStatus(ctx, user, workflow.Failed(xerrors.Errorf("error updating user %w", err)), log)
	}

	// Before we update the MongoDBUser's status to Updated,
	// we need to wait for the cluster to be in a ready state
	// to ensure that the user has been created successfully and is usable.
	if err := waitForReadyState(ctx, conn, log); err != nil {
		return r.updateStatus(ctx, user, workflow.Pending("error waiting for ready state: %s", err.Error()).WithRetry(10), log)
	}

	annotationsToAdd, err := getAnnotationsForUserResource(user)
	if err != nil {
		return r.updateStatus(ctx, user, workflow.Failed(err), log)
	}

	if err := annotations.SetAnnotations(ctx, user, annotationsToAdd, r.client); err != nil {
		return r.updateStatus(ctx, user, workflow.Failed(err), log)
	}

	log.Infow("Finished reconciliation for MongoDBUser!")
	return r.updateStatus(ctx, user, workflow.OK(), log, mdbstatus.NewProjectIdOption(conn.GroupID()), mdbstatus.NewUsernameOption(user.GetUsername()))
}

func waitForReadyState(ctx context.Context, conn om.Connection, log *zap.SugaredLogger) error {
	automationConfig, err := conn.ReadAutomationConfig(ctx)
	if err != nil {
		return err
	}

	processes := automationConfig.Deployment.GetAllProcessNames()
	return om.WaitForReadyState(ctx, conn, processes, false, log)
}

func externalAuthMechanismsAvailable(mechanisms []string) bool {
	return stringutil.ContainsAny(mechanisms,
		util.AutomationConfigLDAPOption,
		util.AutomationConfigX509Option,
		util.AutomationConfigOIDCOption,
	)
}

func getAnnotationsForUserResource(user *userv1.MongoDBUser) (map[string]string, error) {
	finalAnnotations := make(map[string]string)
	specBytes, err := json.Marshal(user.Spec)
	if err != nil {
		return nil, err
	}
	finalAnnotations[util.LastAchievedSpec] = string(specBytes)
	return finalAnnotations, nil
}

func (r *MongoDBUserReconciler) preDeletionCleanup(ctx context.Context, user *userv1.MongoDBUser, conn om.Connection, memberClusterEntries map[string]multicluster.Entry, log *zap.SugaredLogger) (reconcile.Result, error) {
	log.Info("Performing pre deletion cleanup before deleting MongoDBUser")

	err := conn.ReadUpdateAutomationConfig(ctx, func(ac *om.AutomationConfig) error {
		ac.Auth.EnsureUserRemoved(user.RegisteredUsername(), user.Spec.Database)
		return nil
	}, log)
	if err != nil {
		return r.updateStatus(ctx, user, workflow.Failed(xerrors.Errorf("Failed to perform AutomationConfig cleanup: %w", err)), log)
	}

	secretKey := kube.ObjectKey(user.Namespace, user.GetConnectionStringSecretName())
	for clusterName, c := range r.memberClusterSecretClients(memberClusterEntries) {
		if err := c.DeleteSecret(ctx, secretKey); err != nil && !apiErrors.IsNotFound(err) {
			return r.updateStatus(ctx, user, workflow.Failed(xerrors.Errorf("Failed to delete connection string secret from member cluster %s: %w", clusterName, err)), log)
		}
	}

	if finalizerRemoved := controllerutil.RemoveFinalizer(user, util.UserFinalizer); !finalizerRemoved {
		return r.updateStatus(ctx, user, workflow.Failed(xerrors.Errorf("Failed to remove finalizer")), log)
	}

	if err := r.client.Update(ctx, user); err != nil {
		return r.updateStatus(ctx, user, workflow.Failed(xerrors.Errorf("Failed to update the user with the removed finalizer: %w", err)), log)
	}
	return r.updateStatus(ctx, user, workflow.OK(), log)
}

func (r *MongoDBUserReconciler) ensureFinalizer(ctx context.Context, user *userv1.MongoDBUser, log *zap.SugaredLogger) error {
	log.Info("Adding finalizer to the MongoDBUser resource")

	if finalizerAdded := controllerutil.AddFinalizer(user, util.UserFinalizer); finalizerAdded {
		if err := r.client.Update(ctx, user); err != nil {
			return err
		}
	}

	return nil
}
