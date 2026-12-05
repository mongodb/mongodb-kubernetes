package operator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/controllers/searchcontroller"
	mdbcv1 "github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/api/v1" //nolint:depguard
	khandler "github.com/mongodb/mongodb-kubernetes/pkg/handler"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/commoncontroller"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
)

// secretsCheckRequeueAfter is the requeue interval used when CheckSecretsPresence
// reports any per-cluster customer-replicated secret missing. Reconcile returns
// (Result{RequeueAfter: secretsCheckRequeueAfter}, nil) so we don't trigger
// exponential backoff while the customer is fixing the gap.
const (
	secretsCheckRequeueAfter = 30 * time.Second
	searchMongotComponent    = "mongot"
	searchProxyComponent     = "search-proxy"
)

// prepareSearchFuncs are the two pre-reconcile gates shared by the search
// reconcilers. validate checks the full spec; a non-OK status stops the
// reconcile. shouldSkipCluster reports whether another operator owns this CR;
// when it returns false it also narrows spec.clusters down to this operator's
// entry. Removed-cluster cleanup must run between the two gates: after
// validation so a bad spec never drives deletions (cleanup pauses until the
// spec is fixed), and before the narrowing so the full spec decides which
// clusters were removed.
type prepareSearchFuncs struct {
	validate          func(search *searchv1.MongoDBSearch) workflow.Status
	shouldSkipCluster func(search *searchv1.MongoDBSearch, log *zap.SugaredLogger) bool
}

// operatorClusterNotInSearchSpec reports whether this operator serves a named
// cluster that a NON-EMPTY spec.clusters no longer lists — the signal to clean up
// local resources instead of reconciling. Deliberately false for an empty
// spec.clusters: rejecting an empty topology is validation's job, not cleanup's.
func operatorClusterNotInSearchSpec(search *searchv1.MongoDBSearch, operatorClusterName string) bool {
	if operatorClusterName == "" || len(search.Spec.Clusters) == 0 {
		return false
	}
	for _, cluster := range search.Spec.Clusters {
		if cluster.Name == operatorClusterName {
			return false
		}
	}
	return true
}

// newPrepareSearch picks the gates once at construction so Reconcile never
// branches on the operator mode. validate must see the full spec: once
// spec.clusters is narrowed to one entry, the multi-cluster validators skip
// themselves and would let a bad multi-cluster spec through.
func newPrepareSearch(operatorClusterName string) prepareSearchFuncs {
	validateSpec := func(search *searchv1.MongoDBSearch) workflow.Status {
		if vErr := search.ValidateSpec(); vErr != nil {
			return workflow.Invalid("%s", vErr.Error())
		}
		return workflow.OK()
	}
	if operatorClusterName == "" {
		return prepareSearchFuncs{
			validate:          validateSpec,
			shouldSkipCluster: func(*searchv1.MongoDBSearch, *zap.SugaredLogger) bool { return false },
		}
	}
	return prepareSearchFuncs{
		validate: func(search *searchv1.MongoDBSearch) workflow.Status {
			if st := validateSpec(search); !st.IsOK() {
				return st
			}
			if vErr := search.ValidateOperatorPerClusterIndices(); vErr != nil {
				return workflow.Invalid("%s", vErr.Error())
			}
			return workflow.OK()
		},
		shouldSkipCluster: func(search *searchv1.MongoDBSearch, log *zap.SugaredLogger) bool {
			if !search.LocalizeToCluster(operatorClusterName) {
				log.Infof("spec.clusters does not list this operator's cluster %q; skipping (another operator owns this CR)", operatorClusterName)
				return true
			}
			return false
		},
	}
}

type MongoDBSearchReconciler struct {
	kubeClient           kubernetesClient.Client
	watch                *watch.ResourceWatcher
	operatorSearchConfig searchcontroller.OperatorSearchConfig

	memberClusterClientsMap map[string]kubernetesClient.Client // per-cluster Kubernetes client; empty in single-cluster installs
	operatorClusterName     string

	prepareSearch prepareSearchFuncs
}

func newMongoDBSearchReconciler(
	kubeClient client.Client,
	operatorSearchConfig searchcontroller.OperatorSearchConfig,
	memberClustersMap map[string]client.Client,
	operatorClusterName string,
) *MongoDBSearchReconciler {
	clientsMap := make(map[string]kubernetesClient.Client, len(memberClustersMap))
	for k, v := range memberClustersMap {
		clientsMap[k] = kubernetesClient.NewClient(v)
	}

	central := kubernetesClient.NewClient(kubeClient)
	return &MongoDBSearchReconciler{
		kubeClient:              central,
		watch:                   watch.NewResourceWatcher(),
		operatorSearchConfig:    operatorSearchConfig,
		memberClusterClientsMap: clientsMap,
		operatorClusterName:     operatorClusterName,
		prepareSearch:           newPrepareSearch(operatorClusterName),
	}
}

// +kubebuilder:rbac:groups=mongodb.com,resources={mongodbsearch,mongodbsearch/status,mongodbsearch/finalizers},verbs=*,namespace=placeholder
func (r *MongoDBSearchReconciler) Reconcile(ctx context.Context, request reconcile.Request) (res reconcile.Result, e error) {
	log := zap.S().With("MongoDBSearch", request.NamespacedName)
	log.Info("-> MongoDBSearch.Reconcile")

	mdbSearch := &searchv1.MongoDBSearch{}
	if result, err := commoncontroller.GetResource(ctx, r.kubeClient, request, mdbSearch, log); err != nil {
		return result, err
	}

	// Lifecycle handling comes immediately after the fetch: every live CR is
	// registered for finalization before pause or validation, while a deleting
	// CR only runs cleanup, whether or not reconciliation is paused. Both metadata operations use the original,
	// unlocalized object so LocalizeToCluster can never narrow the persisted spec.
	if !mdbSearch.DeletionTimestamp.IsZero() {
		return r.reconcileDeletion(ctx, mdbSearch, log)
	}
	if err := ensureFinalizerOn(ctx, r.kubeClient, mdbSearch, util.SearchFinalizer, log); err != nil {
		return reconcile.Result{}, err
	}

	// Short-circuit: the disable-reconciliation annotation allows to
	// pause reconciliation on a single CR so owned objects can be mutated
	// without the operator reverting them.
	// Useful for tests when the operator is running locally and not in the pod.
	if mdbSearch.IsReconciliationDisabled() {
		log.Infof("MongoDBSearch %s/%s reconciliation disabled by %s annotation; skipping",
			mdbSearch.GetNamespace(), mdbSearch.GetName(), util.DisableReconciliationAnnotation)
		return reconcile.Result{}, nil
	}

	if st := r.prepareSearch.validate(mdbSearch); !st.IsOK() {
		return commoncontroller.UpdateStatus(ctx, r.kubeClient, mdbSearch, st, log)
	}

	// Removed-cluster cleanup runs after validation (an invalid spec must never
	// drive deletions) but on the PRE-localization spec (a narrowed spec would
	// mark sibling clusters as removed). Best-effort: failures are logged, never
	// fail the reconcile, and are retried on the next reconcile of the live CR.
	// The two checks split the cleanup by mode: the member map is only populated
	// in hub-and-spoke, so this call covers that mode; in operator-per-cluster
	// the map is empty and the operatorClusterNotInSearchSpec check below lets
	// each operator clean up its own cluster.
	if err := deleteRemovedMemberClusterResources(ctx, mdbSearch, r.memberClusterClientsMap, deleteMemberSearchResources, log); err != nil {
		log.Warnf("Failed to clean up Search resources on removed member clusters: %v", err)
	}

	if operatorClusterNotInSearchSpec(mdbSearch, r.operatorClusterName) {
		r.watch.RemoveDependentWatchedResources(mdbSearch.NamespacedName())
		if err := deleteLocalSearchResources(ctx, r.kubeClient, mdbSearch, r.operatorClusterName, log); err != nil {
			log.Warnf("Failed to clean up Search resources on removed cluster %q: %v", r.operatorClusterName, err)
		}
		return reconcile.Result{}, nil
	}

	if r.prepareSearch.shouldSkipCluster(mdbSearch, log) {
		return reconcile.Result{}, nil
	}

	searchSource, err := r.getSourceMongoDBForSearch(ctx, r.kubeClient, mdbSearch, log)
	if err != nil {
		return commoncontroller.UpdateStatus(ctx, r.kubeClient, mdbSearch, workflow.Failed(xerrors.Errorf("Waiting for MongoDB source: %s", err)), log)
	}

	if mdbSearch.IsWireprotoEnabled() {
		log.Info("Enabling the mongot wireproto server as required by annotation")
		// the keyfile secret is necessary for wireproto authentication
		r.watch.AddWatchedResourceIfNotAdded(searchSource.KeyfileSecretName(), mdbSearch.Namespace, watch.Secret, mdbSearch.NamespacedName())
	}

	r.registerTLSResourceWatches(mdbSearch, searchSource)

	if mdbSearch.Spec.AutoEmbedding != nil {
		r.watch.AddWatchedResourceIfNotAdded(mdbSearch.Spec.AutoEmbedding.EmbeddingModelAPIKeySecret.Name, mdbSearch.Namespace, watch.Secret, mdbSearch.NamespacedName())
	}

	// Watch the dedicated keyFilePassword secrets so correcting a wrong password (without a cert/key
	// change) triggers a reconcile.
	for _, nn := range []types.NamespacedName{
		mdbSearch.GrpcKeyFilePasswordSecret(),
		mdbSearch.X509KeyFilePasswordSecret(),
		mdbSearch.ScramKeyFilePasswordSecret(),
	} {
		if nn.Name != "" {
			r.watch.AddWatchedResourceIfNotAdded(nn.Name, nn.Namespace, watch.Secret, mdbSearch.NamespacedName())
		}
	}

	// Reconcile when the SCRAM sync-source password changes.
	if mdbSearch.IsSCRAMAuth() {
		ref := mdbSearch.SourceUserPasswordSecretRef()
		r.watch.AddWatchedResourceIfNotAdded(ref.Name, mdbSearch.Namespace, watch.Secret, mdbSearch.NamespacedName())
	}

	// Reconcile when a user-provided client certificate rotates.
	if mdbSearch.IsX509Auth() {
		r.watch.AddWatchedResourceIfNotAdded(mdbSearch.X509ClientCertSecret().Name, mdbSearch.Namespace, watch.Secret, mdbSearch.NamespacedName())
	}
	if mdbSearch.HasScramClientCert() {
		r.watch.AddWatchedResourceIfNotAdded(mdbSearch.ScramClientCertSecret().Name, mdbSearch.Namespace, watch.Secret, mdbSearch.NamespacedName())
	}

	// Watch the user-provided OIDC client secret and IdP CA ConfigMap so rotating either
	// triggers a reconcile: both are mounted directly, and only a reconcile recomputes their
	// content hashes to roll the mongot pods (the callback reads idpCaFile once at startup).
	if mdbSearch.IsOIDCAuth() {
		oidcClientSecretRef := mdbSearch.Spec.Source.OIDC.ClientSecretRef
		r.watch.AddWatchedResourceIfNotAdded(oidcClientSecretRef.Name, mdbSearch.Namespace, watch.Secret, mdbSearch.NamespacedName())
		r.watch.AddWatchedResourceIfNotAdded(mdbSearch.Spec.Source.OIDC.IdPCAConfigMapRef.Name, mdbSearch.Namespace, watch.ConfigMap, mdbSearch.NamespacedName())
	}

	// The no-op mutation reads the state and, as a side effect, repairs legacy
	// owner labels on the state ConfigMap.
	state, err := searchcontroller.MutateSearchState(ctx, r.kubeClient, mdbSearch, func(*searchcontroller.SearchDeploymentState) bool {
		return false
	})
	if err != nil {
		// A concurrent writer bumped the ConfigMap between read and update; retry
		// instead of marking the CR Failed over a transient race.
		if apierrors.IsConflict(err) {
			return commoncontroller.UpdateStatus(ctx, r.kubeClient, mdbSearch, workflow.Pending("Search state was modified concurrently, re-queuing").Requeue(), log)
		}
		return commoncontroller.UpdateStatus(ctx, r.kubeClient, mdbSearch, workflow.Failed(xerrors.Errorf("failed to read or repair search state: %w", err)), log)
	}

	reconcileHelper := searchcontroller.NewMongoDBSearchReconcileHelper(
		r.kubeClient,
		mdbSearch,
		searchSource,
		r.operatorSearchConfig,
		r.memberClusterClientsMap,
		r.operatorClusterName,
		state,
	)

	result, err := reconcileHelper.Reconcile(ctx, log).ReconcileResult()
	if err != nil {
		return result, err
	}

	// Diagnostic only: missing customer-replicated secrets are logged and
	// re-checked after a delay, never failing the reconcile. Skip when reconcile
	// already requeued — its own gates cover that case.
	if result.RequeueAfter == 0 {
		if gaps := searchcontroller.CheckSecretsPresence(ctx, mdbSearch, r.kubeClient, r.memberClusterClientsMap); len(gaps) > 0 {
			r.surfaceMissingSecrets(gaps, log)
			result.RequeueAfter = secretsCheckRequeueAfter
		}
	}
	return result, nil
}

// surfaceMissingSecrets logs one entry per cluster that has gaps. The reconcile
// loop returns RequeueAfter so the controller waits without exponential backoff
// while the customer replicates the missing secrets.
func (r *MongoDBSearchReconciler) surfaceMissingSecrets(
	gaps []searchcontroller.SecretCheckResult,
	log *zap.SugaredLogger,
) {
	for _, g := range gaps {
		clusterLabel := g.Cluster
		if clusterLabel == "" {
			clusterLabel = "central"
		}
		log.Infow("MongoDBSearch missing customer-replicated secrets",
			"cluster", clusterLabel,
			"missing", g.Missing,
		)
	}
}

func (r *MongoDBSearchReconciler) getSourceMongoDBForSearch(ctx context.Context, kubeClient client.Client, search *searchv1.MongoDBSearch, log *zap.SugaredLogger) (searchcontroller.SearchSourceDBResource, error) {
	return getSearchSource(ctx, kubeClient, r.watch, search, log)
}

// reconcileDeletion runs the finalizer lifecycle for an already-deleting
// MongoDBSearch. It deliberately bypasses source lookup, validation, image
// checks and cluster localization: none of them are needed to release owned
// resources, and a bad spec or missing source must never block deletion.
func (r *MongoDBSearchReconciler) reconcileDeletion(ctx context.Context, search *searchv1.MongoDBSearch, log *zap.SugaredLogger) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(search, util.SearchFinalizer) {
		log.Infof("MongoDBSearch %s/%s is deleting without the removal finalizer; nothing to finalize", search.Namespace, search.Name)
		return reconcile.Result{}, nil
	}

	// A paused deletion skips the cleanup, like the other removal finalizers: the annotation is the
	// documented way to finish a deletion whose cleanup cannot succeed. The finalizer is still released,
	// otherwise it would hold the resource forever.
	if search.IsReconciliationDisabled() {
		log.Infof("MongoDBSearch %s/%s cleanup skipped due to %s annotation",
			search.Namespace, search.Name, util.DisableReconciliationAnnotation)
	} else {
		// Metrics owns a separate cleanup (foreground collector termination and
		// Ops Manager host deregistration) with its own finalizer. Wait for it
		// explicitly rather than relying on event ordering; metrics never waits for
		// this controller, so the two cannot deadlock.
		if controllerutil.ContainsFinalizer(search, util.SearchMetricsForwarderFinalizer) {
			log.Infof("MongoDBSearch %s/%s is waiting for the metrics forwarder finalizer to be removed", search.Namespace, search.Name)
			return workflow.Pending("Waiting for the metrics forwarder finalizer to be removed").WithRetry(10).ReconcileResult()
		}

		pending, err := r.finalizeMemberClusterResources(ctx, search, log)
		if err != nil {
			return reconcile.Result{}, err
		}
		if pending {
			return reconcile.Result{RequeueAfter: finalizationPendingRequeue}, nil
		}
	}

	if err := removeFinalizerFrom(ctx, r.kubeClient, search, util.SearchFinalizer, log); err != nil {
		return reconcile.Result{}, err
	}
	r.watch.RemoveDependentWatchedResources(search.NamespacedName())
	return reconcile.Result{}, nil
}

// finalizeMemberClusterResources sweeps every registered member cluster,
// including clusters no longer listed in spec.clusters. Local (central) objects
// are intentionally left to owner-reference garbage collection after the
// finalizer is released: waiting for that GC from inside the finalizer would
// deadlock, and a hub whose own cluster is member-registered must not delete
// central state through the member alias. A member whose locality probe cannot
// be resolved is skipped with an error so the finalizer is retained; the other
// member clients still run.
func (r *MongoDBSearchReconciler) finalizeMemberClusterResources(ctx context.Context, search *searchv1.MongoDBSearch, log *zap.SugaredLogger) (bool, error) {
	var errs error
	pending := false

	for clusterName, memberClient := range r.memberClusterClientsMap {
		if memberClient == nil {
			errs = errors.Join(errs, fmt.Errorf("no Kubernetes client registered for cluster %q", clusterName))
			continue
		}
		local, err := mongoDBSearchIsLocal(ctx, memberClient, search)
		if err != nil {
			// Locality is unresolved, so neither answer is safe: sweeping could
			// delete objects owner-reference GC owns, and skipping could leak
			// them. Report it, keep the finalizer, and let other members progress.
			errs = errors.Join(errs, fmt.Errorf("failed probing whether MongoDBSearch %s is local to cluster %q: %w", search.NamespacedName(), clusterName, err))
			continue
		}
		clusterPending, err := deleteOwnedSearchClusterResourcesForFinalization(ctx, memberClient, clusterName, search, local, log)
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("failed deleting member resources in cluster %q: %w", clusterName, err))
		}
		pending = pending || clusterPending
	}

	required, err := r.requiredCleanupClusters(ctx, search)
	if err != nil {
		return pending, errors.Join(errs, err)
	}
	for clusterName := range required {
		if _, ok := r.memberClusterClientsMap[clusterName]; !ok {
			errs = errors.Join(errs, fmt.Errorf("no Kubernetes client registered for cluster %q", clusterName))
		}
	}

	return pending, errs
}

// requiredCleanupClusters returns the cluster names that need a registered Kubernetes client for
// cleanup. In hub mode that is every named current spec cluster plus every cluster still recorded
// in the persisted metrics topology: a cluster removed from the spec can still own resources, and
// a missing client must not be reported as successful cleanup. Operator-per-cluster mode has no
// sibling clients by design and only cleans its own cluster, so it requires none.
func (r *MongoDBSearchReconciler) requiredCleanupClusters(ctx context.Context, search *searchv1.MongoDBSearch) (map[string]struct{}, error) {
	required := make(map[string]struct{})
	if r.operatorClusterName != "" {
		return required, nil
	}

	for _, cluster := range search.Spec.Clusters {
		if cluster.Name != "" {
			required[cluster.Name] = struct{}{}
		}
	}

	store := NewStateStore[searchTopologyState](metricsForwarderStateOwner{MongoDBSearch: search}, search.GetOwnerReferences(), r.kubeClient)
	topology, err := store.ReadState(ctx)
	if apierrors.IsNotFound(err) {
		return required, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the persisted metrics topology for cleanup verification: %w", err)
	}
	for clusterName := range topology.Clusters {
		if clusterName != "" {
			required[clusterName] = struct{}{}
		}
	}
	return required, nil
}

// searchLocalityProbeTimeout bounds the member cached read that proves whether a
// MongoDBSearch CR incarnation is local to that member. A member with the Search
// CRD installed but without list/watch RBAC for it never syncs that informer, so
// an unbounded cached Get would block this reconcile forever.
const searchLocalityProbeTimeout = 5 * time.Second

// mongoDBSearchIsLocal reports whether this member client can read the exact CR incarnation. Owner
// references alone do not prove locality: a hub writes them for objects it provisions, and an old
// router bug could leave a matching reference on a member that does not even have the CRD, where
// native garbage collection will never remove the object.
//
// Only a definitive answer resolves locality. A missing object or GVK means the CR is not local; a
// bounded read that times out (for example because the member cache cannot sync the GVK) or that is
// forbidden/transient is returned as an error so cleanup keeps the finalizer and retries instead of
// treating the unresolved client as non-local and deleting objects that owner-reference GC owns.
func mongoDBSearchIsLocal(ctx context.Context, c kubernetesClient.Client, search *searchv1.MongoDBSearch) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, searchLocalityProbeTimeout)
	defer cancel()

	existing := &searchv1.MongoDBSearch{}
	if err := c.Get(probeCtx, search.NamespacedName(), existing); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	return existing.UID == search.UID, nil
}

// deleteOwnedSearchClusterResourcesForFinalization reaps the label-owned Search
// resources that will not be collected by native garbage collection and reports
// whether any remain. Resources carrying a valid local owner reference (central
// state, credentials and workloads) are left to GC; that is what makes a named
// central-as-member topology safe: its named-member workloads carry no owner
// reference even though the member client addresses the central API, so they are
// deleted here instead of leaking. Required central bookkeeping ConfigMaps are
// protected by name as well, because the generic finalization helper only knows
// about "<name>-state".
func deleteOwnedSearchClusterResourcesForFinalization(ctx context.Context, c kubernetesClient.Client, clusterName string, search *searchv1.MongoDBSearch, local bool, log *zap.SugaredLogger) (bool, error) {
	listOptions := &client.ListOptions{
		Namespace:     search.Namespace,
		LabelSelector: labels.SelectorFromValidatedSet(search.GetOwnerLabels()),
	}
	kinds := []struct {
		kind string
		list client.ObjectList
	}{
		{kind: "Services", list: &corev1.ServiceList{}},
		{kind: "StatefulSets", list: &appsv1.StatefulSetList{}},
		{kind: "ConfigMaps", list: &corev1.ConfigMapList{}},
		{kind: "Secrets", list: &corev1.SecretList{}},
		{kind: "Deployments", list: &appsv1.DeploymentList{}},
	}

	var errs error
	for _, entry := range kinds {
		if err := c.List(ctx, entry.list, listOptions); err != nil {
			errs = errors.Join(errs, xerrors.Errorf("failed listing %s of MongoDBSearch %s in cluster %q: %w", entry.kind, search.NamespacedName(), clusterName, err))
			continue
		}
		items, err := meta.ExtractList(entry.list)
		if err != nil {
			errs = errors.Join(errs, xerrors.Errorf("failed extracting %s of MongoDBSearch %s in cluster %q: %w", entry.kind, search.NamespacedName(), clusterName, err))
			continue
		}
		for _, item := range items {
			obj, ok := item.(client.Object)
			if !ok {
				continue
			}
			switch {
			case isProtectedSearchBookkeeping(obj, search):
				log.Infof("Preserving central Search bookkeeping %T %s/%s in cluster %s during finalization", obj, obj.GetNamespace(), obj.GetName(), clusterName)
				continue
			case local && hasLocalSearchOwnerReference(obj, search):
				log.Infof("Leaving %T %s/%s in cluster %s to owner-reference garbage collection", obj, obj.GetNamespace(), obj.GetName(), clusterName)
				continue
			}
			if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				errs = errors.Join(errs, xerrors.Errorf("failed deleting %T %s/%s in cluster %q: %w", obj, obj.GetNamespace(), obj.GetName(), clusterName, err))
			}
		}
	}

	pending := false
	for _, entry := range kinds {
		if err := c.List(ctx, entry.list, listOptions); err != nil {
			errs = errors.Join(errs, xerrors.Errorf("failed verifying removal of %s of MongoDBSearch %s in cluster %q: %w", entry.kind, search.NamespacedName(), clusterName, err))
			continue
		}
		items, err := meta.ExtractList(entry.list)
		if err != nil {
			errs = errors.Join(errs, xerrors.Errorf("failed extracting %s of MongoDBSearch %s in cluster %q: %w", entry.kind, search.NamespacedName(), clusterName, err))
			continue
		}
		for _, item := range items {
			obj, ok := item.(client.Object)
			if !ok || isProtectedSearchBookkeeping(obj, search) || (local && hasLocalSearchOwnerReference(obj, search)) {
				continue
			}
			pending = true
			log.Infof("%s associated with %s are still present in cluster %s after the delete request", entry.kind, search.NamespacedName(), clusterName)
			break
		}
	}
	return pending, errs
}

// protectedSearchBookkeepingConfigMapNames are the central-only state stores.
// "<name>-state" is the generic source StateStore; the other two are Search's
// routing state and metrics-forwarder topology state.
func protectedSearchBookkeepingConfigMapNames(search *searchv1.MongoDBSearch) map[string]struct{} {
	return map[string]struct{}{
		search.Name + "-state":                     {},
		searchcontroller.SearchStateCMName(search): {},
		metricsForwarderStateConfigMapName(search): {},
	}
}

func isProtectedSearchBookkeeping(obj client.Object, search *searchv1.MongoDBSearch) bool {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok {
		return false
	}
	_, protected := protectedSearchBookkeepingConfigMapNames(search)[cm.Name]
	return protected
}

// hasLocalSearchOwnerReference reports whether the object names this
// MongoDBSearch incarnation as an owner. It is only meaningful together with a
// proven local cluster; a reference alone does not make native GC applicable.
func hasLocalSearchOwnerReference(obj client.Object, search *searchv1.MongoDBSearch) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == "MongoDBSearch" && ref.Name == search.Name && ref.UID == search.UID {
			return true
		}
	}
	return false
}

// deleteMemberSearchResources reaps one removed cluster's label-owned Search
// resources. The state ConfigMap is deliberately absent: it lives on the
// central cluster only, and a hub whose own cluster is member-registered would
// otherwise delete the live central state — see deleteLocalSearchResources.
func deleteMemberSearchResources(ctx context.Context, c kubernetesClient.Client, search *searchv1.MongoDBSearch, clusterName string, log *zap.SugaredLogger) error {
	errs := errors.Join(
		searchcontroller.DeleteAllOwnedResources(ctx, c, search, clusterName, "StatefulSet", searchMongotComponent, &appsv1.StatefulSetList{}, log),
		searchcontroller.DeleteAllOwnedResources(ctx, c, search, clusterName, "headless Service", searchMongotComponent, &corev1.ServiceList{}, log),
		searchcontroller.DeleteAllOwnedResources(ctx, c, search, clusterName, "proxy Service", searchProxyComponent, &corev1.ServiceList{}, log),
		searchcontroller.DeleteAllOwnedResources(ctx, c, search, clusterName, "ConfigMap", searchMongotComponent, &corev1.ConfigMapList{}, log),
		searchcontroller.DeleteAllOwnedResources(ctx, c, search, clusterName, "Secret", searchMongotComponent, &corev1.SecretList{}, log),
	)
	for _, s := range []struct{ kind, name string }{
		{"x509 client auth Secret", search.X509OperatorManagedSecret().Name},
		{"SCRAM client auth Secret", search.ScramClientCertOperatorManagedSecret().Name},
	} {
		_, err := searchcontroller.DeleteOwnedResource(ctx, c, search, clusterName, s.kind, "",
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: s.name, Namespace: search.Namespace}}, log)
		errs = errors.Join(errs, err)
	}
	return errs
}

// deleteLocalSearchResources additionally deletes the central state ConfigMap:
// it runs only when THIS operator's own cluster was removed from spec.clusters.
func deleteLocalSearchResources(ctx context.Context, c kubernetesClient.Client, search *searchv1.MongoDBSearch, clusterName string, log *zap.SugaredLogger) error {
	stateCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      searchcontroller.SearchStateCMName(search),
			Namespace: search.Namespace,
		},
	}
	_, stateErr := searchcontroller.DeleteOwnedResource(ctx, c, search, clusterName, "state ConfigMap", "", stateCM, log)
	return errors.Join(deleteMemberSearchResources(ctx, c, search, clusterName, log), stateErr)
}

func deleteEnvoySearchResources(ctx context.Context, c kubernetesClient.Client, search *searchv1.MongoDBSearch, clusterName string, log *zap.SugaredLogger) error {
	return errors.Join(
		searchcontroller.DeleteAllOwnedResources(ctx, c, search, clusterName, "Deployment", searchProxyComponent, &appsv1.DeploymentList{}, log),
		searchcontroller.DeleteAllOwnedResources(ctx, c, search, clusterName, "ConfigMap", searchProxyComponent, &corev1.ConfigMapList{}, log),
	)
}

// deleteRemovedMemberClusterResources deletes the label-owned Search resources
// on every member cluster that is no longer listed in spec.clusters.
// Best-effort: one cluster's failure never blocks the others, and anything
// missed is retried on the next reconcile of the still-live CR.
func deleteRemovedMemberClusterResources(
	ctx context.Context,
	search *searchv1.MongoDBSearch,
	memberClients map[string]kubernetesClient.Client,
	deleteResources func(ctx context.Context, c kubernetesClient.Client, search *searchv1.MongoDBSearch, clusterName string, log *zap.SugaredLogger) error,
	log *zap.SugaredLogger,
) error {
	// An unnamed entry deploys on the central cluster, which may itself be
	// member-registered under a name the spec never lists; sweeping members
	// would delete the live local deployment. Unnamed entries are only legal
	// at len==1, so this check is exact.
	if len(search.Spec.Clusters) == 1 && search.Spec.Clusters[0].Name == "" {
		return nil
	}
	desired := make(map[string]struct{}, len(search.Spec.Clusters))
	for _, cluster := range search.Spec.Clusters {
		desired[cluster.Name] = struct{}{}
	}
	var errs error
	for clusterName, memberClient := range memberClients {
		if _, ok := desired[clusterName]; ok {
			continue
		}
		if err := deleteResources(ctx, memberClient, search, clusterName, log); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	return errs
}

type mongoDBSearchResourceWatch struct {
	obj        client.Object
	handler    handler.EventHandler
	predicates []predicate.Predicate
}

func centralMongoDBSearchResourceWatches(r *MongoDBSearchReconciler) []mongoDBSearchResourceWatch {
	searchOwnerHandler := handler.EnqueueRequestsFromMapFunc(khandler.EnqueueMemberClusterObjectToSearch)
	searchOwnerPredicates := []predicate.Predicate{watch.PredicatesForMultiClusterSearchResource()}
	return []mongoDBSearchResourceWatch{
		// Finalization runs from Reconcile under the SearchFinalizer; delete
		// events use the standard enqueue handler like every other event.
		{
			obj:     &searchv1.MongoDBSearch{},
			handler: &handler.EnqueueRequestForObject{},
		},
		{
			obj:     &mdbv1.MongoDB{},
			handler: &watch.ResourcesHandler{ResourceType: watch.MongoDB, ResourceWatcher: r.watch},
		},
		{
			obj:     &mdbcv1.MongoDBCommunity{},
			handler: &watch.ResourcesHandler{ResourceType: "MongoDBCommunity", ResourceWatcher: r.watch},
		},
		{
			obj:        &appsv1.Deployment{},
			handler:    searchOwnerHandler,
			predicates: searchOwnerPredicates,
		},
		{
			obj:        &appsv1.StatefulSet{},
			handler:    searchOwnerHandler,
			predicates: searchOwnerPredicates,
		},
		{
			obj:        &corev1.Service{},
			handler:    searchOwnerHandler,
			predicates: searchOwnerPredicates,
		},
		{
			obj:     &corev1.Secret{},
			handler: &watch.ResourcesHandler{ResourceType: watch.Secret, ResourceWatcher: r.watch},
		},
		{
			obj:     &corev1.ConfigMap{},
			handler: &watch.ResourcesHandler{ResourceType: watch.ConfigMap, ResourceWatcher: r.watch},
		},
	}
}

func memberMongoDBSearchResourceWatches(r *MongoDBSearchReconciler) []mongoDBSearchResourceWatch {
	searchOwnerHandler := handler.EnqueueRequestsFromMapFunc(khandler.EnqueueMemberClusterObjectToSearch)
	searchOwnerPredicates := []predicate.Predicate{watch.PredicatesForMultiClusterSearchResource()}
	return []mongoDBSearchResourceWatch{
		{
			obj:        &appsv1.Deployment{},
			handler:    searchOwnerHandler,
			predicates: searchOwnerPredicates,
		},
		{
			obj:        &appsv1.StatefulSet{},
			handler:    searchOwnerHandler,
			predicates: searchOwnerPredicates,
		},
		{
			obj:        &corev1.Service{},
			handler:    searchOwnerHandler,
			predicates: searchOwnerPredicates,
		},
		{
			obj:        &corev1.ConfigMap{},
			handler:    searchOwnerHandler,
			predicates: searchOwnerPredicates,
		},
		{
			// Referenced user-provided ConfigMaps (e.g. the OIDC IdP CA) carry no
			// search-owner labels; route them by name through the dependency watcher.
			obj:     &corev1.ConfigMap{},
			handler: &watch.ResourcesHandler{ResourceType: watch.ConfigMap, ResourceWatcher: r.watch},
		},
		{
			obj:        &corev1.Secret{},
			handler:    searchOwnerHandler,
			predicates: searchOwnerPredicates,
		},
		{
			// Referenced user-provided Secrets (e.g. the OIDC client secret) carry no
			// search-owner labels, so they route by name through the dependency watcher
			// and member-cluster rotations reconcile like central ones.
			obj:     &corev1.Secret{},
			handler: &watch.ResourcesHandler{ResourceType: watch.Secret, ResourceWatcher: r.watch},
		},
	}
}

func (r *MongoDBSearchReconciler) registerTLSResourceWatches(mdbSearch *searchv1.MongoDBSearch, searchSource searchcontroller.SearchSourceDBResource) {
	if tlsSourceConfig := searchSource.TLSConfig(); tlsSourceConfig != nil {
		for wType, resources := range tlsSourceConfig.ResourcesToWatch {
			for _, resource := range resources {
				r.watch.AddWatchedResourceIfNotAdded(resource.Name, resource.Namespace, wType, mdbSearch.NamespacedName())
			}
		}
	}
	if mdbSearch.Spec.Security.TLS == nil {
		return
	}
	if shardedSource, ok := searchSource.(searchcontroller.SearchSourceShardedDeployment); ok {
		for _, cluster := range mdbSearch.Spec.Clusters {
			for _, shardName := range shardedSource.GetShardNames() {
				sourceSecretNsName := mdbSearch.TLSSecretForClusterShard(cluster.ResolveIndex(), shardName)
				r.watch.AddWatchedResourceIfNotAdded(sourceSecretNsName.Name, sourceSecretNsName.Namespace, watch.Secret, mdbSearch.NamespacedName())
			}
		}
		return
	}
	for _, secret := range []types.NamespacedName{
		mdbSearch.TLSSecretNamespacedName(),
		mdbSearch.TLSOperatorSecretNamespacedName(),
	} {
		r.watch.AddWatchedResourceIfNotAdded(secret.Name, secret.Namespace, watch.Secret, mdbSearch.NamespacedName())
	}
}

// getSearchSource resolves the source database for a MongoDBSearch resource.
// Shared by both the main search controller and the Envoy controller.
func getSearchSource(ctx context.Context, kubeClient client.Client, watcher *watch.ResourceWatcher, search *searchv1.MongoDBSearch, log *zap.SugaredLogger) (searchcontroller.SearchSourceDBResource, error) {
	if search.IsExternalMongoDBSource() {
		externalSpec := search.Spec.Source.ExternalMongoDBSource
		if search.IsExternalSourceSharded() {
			return searchcontroller.NewShardedExternalSearchSource(search.Namespace, externalSpec), nil
		}
		return searchcontroller.NewExternalSearchSource(search.Namespace, externalSpec), nil
	}

	sourceMongoDBResourceRef := search.GetMongoDBResourceRef()
	if sourceMongoDBResourceRef == nil {
		return nil, xerrors.New("MongoDBSearch source MongoDB resource reference is not set")
	}

	sourceName := types.NamespacedName{Namespace: search.GetNamespace(), Name: sourceMongoDBResourceRef.Name}
	log.Infof("Looking up Search source %s", sourceName)

	mdb := &mdbv1.MongoDB{}
	if err := kubeClient.Get(ctx, sourceName, mdb); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, xerrors.Errorf("error getting MongoDB %s: %w", sourceName, err)
		}
	} else {
		watcher.AddWatchedResourceIfNotAdded(sourceMongoDBResourceRef.Name, sourceMongoDBResourceRef.Namespace, watch.MongoDB, search.NamespacedName())
		if mdb.GetResourceType() == mdbv1.ShardedCluster {
			return searchcontroller.NewShardedInternalSearchSource(mdb, search), nil
		}
		return searchcontroller.NewEnterpriseResourceSearchSource(mdb), nil
	}

	mdbc := &mdbcv1.MongoDBCommunity{}
	if err := kubeClient.Get(ctx, sourceName, mdbc); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, xerrors.Errorf("error getting MongoDBCommunity %s: %w", sourceName, err)
		}
	} else {
		watcher.AddWatchedResourceIfNotAdded(sourceMongoDBResourceRef.Name, sourceMongoDBResourceRef.Namespace, "MongoDBCommunity", search.NamespacedName())
		return searchcontroller.NewCommunityResourceSearchSource(mdbc), nil
	}

	return nil, xerrors.Errorf("No database resource named %s found", sourceName)
}

func mdbcSearchIndexBuilder(rawObj client.Object) []string {
	mdbSearch := rawObj.(*searchv1.MongoDBSearch)
	resourceRef := mdbSearch.GetMongoDBResourceRef()
	if resourceRef == nil {
		return []string{}
	}

	return []string{resourceRef.Namespace + "/" + resourceRef.Name}
}

func AddMongoDBSearchController(
	ctx context.Context,
	mgr manager.Manager,
	operatorSearchConfig searchcontroller.OperatorSearchConfig,
	memberClusterObjectsMap map[string]cluster.Cluster,
	operatorClusterName string,
) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &searchv1.MongoDBSearch{}, searchv1.MongoDBSearchIndexFieldName, mdbcSearchIndexBuilder); err != nil {
		return err
	}

	r := newMongoDBSearchReconciler(
		mgr.GetClient(),
		operatorSearchConfig,
		multicluster.ClustersMapToClientMap(memberClusterObjectsMap),
		operatorClusterName,
	)

	c, err := controller.New(util.MongoDbSearchController, mgr, controller.Options{
		Reconciler:              r,
		MaxConcurrentReconciles: env.ReadIntOrDefault(util.MaxConcurrentReconcilesEnv, 1), // nolint:forbidigo
	})
	if err != nil {
		return err
	}

	for _, w := range centralMongoDBSearchResourceWatches(r) {
		if err := c.Watch(source.Kind[client.Object](mgr.GetCache(), w.obj, w.handler, w.predicates...)); err != nil {
			return xerrors.Errorf("failed to set MongoDBSearch central watch for %T: %w", w.obj, err)
		}
	}

	// Per-member-cluster watches. Empty memberClusterObjectsMap (single-cluster
	// install) skips them entirely — there is nothing to watch.
	if len(memberClusterObjectsMap) > 0 {
		// Per-member-cluster watches map events back to the parent MongoDBSearch
		// via the search-owner labels (cross-cluster owner refs do not GC).
		for k, v := range memberClusterObjectsMap {
			for _, w := range memberMongoDBSearchResourceWatches(r) {
				if err := c.Watch(source.Kind[client.Object](v.GetCache(), w.obj, w.handler, w.predicates...)); err != nil {
					return xerrors.Errorf("failed to set MongoDBSearch member-cluster watch on %s for %T: %w", k, w.obj, err)
				}
			}
		}
	}

	return nil
}
