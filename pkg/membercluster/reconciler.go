// Package membercluster contains the operator-side wiring that keeps the member-cluster
// registry in sync with the MemberCluster CRs and their per-cluster credential Secrets.
package membercluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	restclient "k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	operatorv1 "github.com/mongodb/mongodb-kubernetes/api/operator/v1"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

// Reconciler is the controller for MemberCluster CRs. For every CR it keeps the provider
// entry in sync with the CR and its credential Secret: the entry is (re)built when the CR
// generation or the credential kubeconfig hash changes and removed when the CR is deleted.
// Credential rotation and late Secret creation are picked up via the Secret watch; there
// is no periodic requeue.
type Reconciler struct {
	client      client.Client
	namespace   string
	providerMgr *providerManager
}

func NewReconciler(baseCtx context.Context, c client.Client, namespace string, clientTimeout time.Duration, provider *multicluster.Provider, newCluster func(restConfig *restclient.Config) (cluster.Cluster, error)) *Reconciler {
	return &Reconciler{
		client:      c,
		namespace:   namespace,
		providerMgr: newProviderManager(baseCtx, c, clientTimeout, provider, newCluster),
	}
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	// providerManager.Start drains the per-entry cluster goroutines on manager shutdown.
	if err := mgr.Add(r.providerMgr); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("membercluster").
		// One worker by design: reconciles are cheap and infrequent.
		// This makes providerManager's implementation a little simpler,
		// but it still needs locking internally to manage concurrent access to its entries.
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		For(&operatorv1.MemberCluster{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.mapCredentialSecretToMemberClusters)).
		// For() enqueues only the changed MemberCluster. When CRs duplicate spec.clusterName
		// (an edge case), a change to one of them (e.g. deleting the winner) must also
		// re-reconcile the others claiming the same name.
		Watches(&operatorv1.MemberCluster{}, handler.EnqueueRequestsFromMapFunc(r.mapMemberClusterToSameClusterNameClaimants), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Complete(r)
}

// mapMemberClusterToSameClusterNameClaimants enqueues every other MemberCluster CR that
// claims the same spec.clusterName as the given one. On update it is invoked for both the
// old and the new object, so a clusterName change notifies both groups.
func (r *Reconciler) mapMemberClusterToSameClusterNameClaimants(ctx context.Context, obj client.Object) []reconcile.Request {
	changed, ok := obj.(*operatorv1.MemberCluster)
	if !ok || changed.Namespace != r.namespace {
		return nil
	}
	var list operatorv1.MemberClusterList
	if err := r.client.List(ctx, &list, client.InNamespace(r.namespace)); err != nil {
		zap.S().Errorf("failed to list MemberCluster resources in %s: %v", r.namespace, err)
		return nil
	}
	var requests []reconcile.Request
	for _, mc := range list.Items {
		if mc.Name != changed.Name && mc.Spec.ClusterName == changed.Spec.ClusterName {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: mc.Name, Namespace: mc.Namespace},
			})
		}
	}
	return requests
}

// mapCredentialSecretToMemberClusters enqueues every MemberCluster CR that references
// the given Secret as its credential, so credential rotation and late Secret creation
// reconcile the affected clusters.
func (r *Reconciler) mapCredentialSecretToMemberClusters(ctx context.Context, obj client.Object) []reconcile.Request {
	// A credential Secret is read from the namespace of the MemberCluster CR that
	// references it, and MemberCluster CRs are only listed from the operator namespace.
	if obj.GetNamespace() != r.namespace {
		return nil
	}
	var list operatorv1.MemberClusterList
	if err := r.client.List(ctx, &list, client.InNamespace(r.namespace)); err != nil {
		zap.S().Errorf("failed to list MemberCluster resources in %s: %v", r.namespace, err)
		return nil
	}
	var requests []reconcile.Request
	for _, mc := range list.Items {
		if mc.Spec.CredentialSecretRef.Name == obj.GetName() {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: mc.Name, Namespace: mc.Namespace},
			})
		}
	}
	return requests
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := zap.S().With("membercluster", req.NamespacedName)

	existing := &operatorv1.MemberCluster{}
	if err := r.client.Get(ctx, req.NamespacedName, existing); err != nil {
		if apierrors.IsNotFound(err) {
			// The CR was deleted, so we need to remove the provider entry.
			r.providerMgr.remove(ctx, req.Name, log)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	reconciled := existing.DeepCopy()
	reconcileErr := r.reconcile(ctx, reconciled, log)

	if !equality.Semantic.DeepEqual(existing.Status, reconciled.Status) {
		if err := r.client.Status().Patch(ctx, reconciled, client.MergeFrom(existing)); err != nil {
			reconcileErr = errors.Join(reconcileErr, fmt.Errorf("error updating status: %w", err))
		}
	}
	return ctrl.Result{}, reconcileErr
}

func (r *Reconciler) reconcile(ctx context.Context, mc *operatorv1.MemberCluster, log *zap.SugaredLogger) error {
	err := r.providerMgr.sync(ctx, mc, log)
	switch {
	case err == nil:
		setRegisteredCondition(mc, metav1.ConditionTrue, operatorv1.MemberClusterConditionReasonRegistered,
			fmt.Sprintf("Member cluster %q is registered", mc.Spec.ClusterName))
		return nil
	case errors.Is(err, errClusterNameConflict):
		log.Warnf("Ignoring MemberCluster: %v", err)
		setRegisteredCondition(mc, metav1.ConditionFalse, operatorv1.MemberClusterConditionReasonClusterNameConflict, err.Error())
		return nil
	case errors.Is(err, errInvalidCredentials):
		log.Warnf("Member cluster %q credentials unusable: %v", mc.Spec.ClusterName, err)
		setRegisteredCondition(mc, metav1.ConditionFalse, operatorv1.MemberClusterConditionReasonInvalidCredentials, err.Error())
		return nil
	default:
		return err
	}
}

func setRegisteredCondition(mc *operatorv1.MemberCluster, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&mc.Status.Conditions, metav1.Condition{
		Type:               operatorv1.MemberClusterConditionTypeRegistered,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: mc.Generation,
	})
}
