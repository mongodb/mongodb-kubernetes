package watch

import (
	"reflect"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1 "k8s.io/api/apps/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	userv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/user"
	"github.com/mongodb/mongodb-kubernetes/pkg/handler"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
)

func PredicatesForUser() predicate.Funcs {
	return predicate.Funcs{
		// don't update users on status changes
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldResource := e.ObjectOld.(*userv1.MongoDBUser)
			newResource := e.ObjectNew.(*userv1.MongoDBUser)

			oldSpecAnnotation := oldResource.GetAnnotations()[util.LastAchievedSpec]
			newSpecAnnotation := newResource.GetAnnotations()[util.LastAchievedSpec]

			// don't handle an update to just the previous spec annotation if they are not the same.
			// this prevents the operator triggering reconciliations on resource that it is updating itself.
			if !reflect.DeepEqual(oldSpecAnnotation, newSpecAnnotation) {
				return false
			}

			return reflect.DeepEqual(oldResource.GetStatus(), newResource.GetStatus())
		},
	}
}

func PredicatesForOpsManager() predicate.Funcs {
	return predicate.Funcs{
		// don't update ops manager on status changes
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldResource := e.ObjectOld.(*omv1.MongoDBOpsManager)
			newResource := e.ObjectNew.(*omv1.MongoDBOpsManager)

			// A deletion timestamp change must enqueue cleanup. The finalizer keeps the object
			// until Reconcile removes it, so this update is the only delete notification, even
			// when the status or last-achieved-spec annotation changed in the same event.
			if !newResource.DeletionTimestamp.IsZero() {
				return true
			}

			oldSpecAnnotation := oldResource.GetAnnotations()[util.LastAchievedSpec]
			newSpecAnnotation := newResource.GetAnnotations()[util.LastAchievedSpec]

			// don't handle an update to just the previous spec annotation if they are not the same.
			// this prevents the operator triggering reconciliations on resource that it is updating itself.
			if !reflect.DeepEqual(oldSpecAnnotation, newSpecAnnotation) {
				return false
			}
			// check if any one of the vault annotations are different in revision
			if vault.IsVaultSecretBackend() {

				for _, e := range oldResource.GetSecretsMountedIntoPod() {
					if oldResource.GetAnnotations()[e] != newResource.GetAnnotations()[e] {
						return true
					}
				}

				if oldResource.IsInternalAppDB() {
					for _, e := range oldResource.Spec.AppDB.GetSecretsMountedIntoPod() {
						if oldResource.GetAnnotations()[e] != newResource.GetAnnotations()[e] {
							return true
						}
					}
				}
				return false
			}

			return reflect.DeepEqual(oldResource.GetStatus(), newResource.GetStatus())
		},
	}
}

func PredicatesForMongoDB(resourceType mdbv1.ResourceType) predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(createEvent event.CreateEvent) bool {
			resource := createEvent.Object.(*mdbv1.MongoDB)
			return resource.Spec.ResourceType == resourceType
		},
		DeleteFunc: func(deleteEvent event.DeleteEvent) bool {
			resource := deleteEvent.Object.(*mdbv1.MongoDB)
			return resource.Spec.ResourceType == resourceType
		},
		GenericFunc: func(genericEvent event.GenericEvent) bool {
			resource := genericEvent.Object.(*mdbv1.MongoDB)
			return resource.Spec.ResourceType == resourceType
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldResource := e.ObjectOld.(*mdbv1.MongoDB)
			newResource := e.ObjectNew.(*mdbv1.MongoDB)

			// A deletion timestamp change must enqueue cleanup. The finalizer keeps
			// the object until Reconcile removes it, so this update is the only
			// delete notification for a Vault-backed resource with unchanged
			// secret annotations.
			if !newResource.DeletionTimestamp.IsZero() {
				return newResource.Spec.ResourceType == resourceType
			}

			oldSpecAnnotation := oldResource.GetAnnotations()[util.LastAchievedSpec]
			newSpecAnnotation := newResource.GetAnnotations()[util.LastAchievedSpec]

			// don't handle an update to just the previous spec annotation if they are not the same.
			// this prevents the operator triggering reconciliations on resource that it is updating itself.
			if !reflect.DeepEqual(oldSpecAnnotation, newSpecAnnotation) {
				return false
			}

			// check if any one of the vault annotations are different in revision
			if vault.IsVaultSecretBackend() {
				vaultReconcile := false
				credentialsAnnotation := newResource.Spec.Credentials
				if oldResource.GetAnnotations()[credentialsAnnotation] != newResource.GetAnnotations()[credentialsAnnotation] {
					vaultReconcile = true
				}
				for _, e := range oldResource.GetSecretsMountedIntoDBPod(oldResource.Status.ProjectId) {
					if oldResource.GetAnnotations()[e] != newResource.GetAnnotations()[e] {
						vaultReconcile = true
					}
				}
				return newResource.Spec.ResourceType == resourceType && vaultReconcile
			}

			// ignore events that aren't related to our target Resource and any changes done to the status
			// (it's the controller that has made those changes, not user)
			return newResource.Spec.ResourceType == resourceType &&
				reflect.DeepEqual(oldResource.GetStatus(), newResource.GetStatus())
		},
	}
}

func PredicatesForStatefulSet() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSts := e.ObjectOld.(*appsv1.StatefulSet)
			newSts := e.ObjectNew.(*appsv1.StatefulSet)

			// the reverse-migration release request is an annotation-only update; without letting
			// it through, the AppDB-role MongoDB CR never learns it must release its StatefulSet
			if oldSts.Annotations[util.AppDBReverseMigrationReadyAnnotation] != newSts.Annotations[util.AppDBReverseMigrationReadyAnnotation] {
				return true
			}

			val, ok := newSts.Annotations["type"]

			if ok && val == "Replicaset" {
				return statefulSetReadinessStatusChanged(oldSts, newSts)
			}
			return false
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return false
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
		CreateFunc: func(e event.CreateEvent) bool {
			return false
		},
	}
}

func PredicatesForShardedStatefulSet() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSts := e.ObjectOld.(*appsv1.StatefulSet)
			newSts := e.ObjectNew.(*appsv1.StatefulSet)

			val, ok := newSts.Annotations["type"]
			if ok && val == "ShardedCluster" {
				return statefulSetReadinessStatusChanged(oldSts, newSts)
			}
			return false
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { return false },
		GenericFunc: func(e event.GenericEvent) bool { return false },
		CreateFunc:  func(e event.CreateEvent) bool { return false },
	}
}

// PredicatesForOpsManagerStatefulSet is the predicate for the central cluster StatefulSet watch
// of the Ops Manager reconciler. Ownership is resolved by the owner handler, so unlike the
// database predicates this does not gate on a "type" annotation, which Ops Manager and AppDB
// StatefulSets do not carry. It reacts to StatefulSet readiness status changes.
func PredicatesForOpsManagerStatefulSet() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSts := e.ObjectOld.(*appsv1.StatefulSet)
			newSts := e.ObjectNew.(*appsv1.StatefulSet)
			return statefulSetReadinessStatusChanged(oldSts, newSts)
		},
		DeleteFunc:  func(e event.DeleteEvent) bool { return false },
		GenericFunc: func(e event.GenericEvent) bool { return false },
		CreateFunc:  func(e event.CreateEvent) bool { return false },
	}
}

func statefulSetReadinessStatusChanged(oldSts, newSts *appsv1.StatefulSet) bool {
	return !reflect.DeepEqual(oldSts.Status, newSts.Status) && (!statefulSetIsReady(oldSts) || !statefulSetIsReady(newSts))
}

func statefulSetIsReady(sts *appsv1.StatefulSet) bool {
	if sts.Spec.Replicas == nil {
		return false
	}
	wanted := *sts.Spec.Replicas
	return sts.Status.UpdatedReplicas == wanted &&
		sts.Status.ReadyReplicas == wanted &&
		sts.Status.Replicas == wanted &&
		sts.Status.ObservedGeneration == sts.Generation
}

// PredicatesForMultiClusterSearchResource filters watch events for resources
// the MongoDBSearch controller places in member clusters. Owner references do
// not cross cluster boundaries, so identification is by the search-owner
// labels (handler.MongoDBSearchOwnerNameLabel +
// handler.MongoDBSearchOwnerNamespaceLabel) rather than ownerRef.
//
// Create and Delete pass through only when both labels are present. Update
// passes if either side carries them, so label add/remove transitions also
// reconcile. Generic drops everything (informer-resync noise).
//
// Aligned with handler.EnqueueMemberClusterObjectToSearch — both readers
// share the same label scheme.
func PredicatesForMultiClusterSearchResource() predicate.Funcs {
	hasOwnerLabels := func(obj client.Object) bool {
		return handler.MapMemberClusterObjectToSearch(obj) != (reconcile.Request{})
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return hasOwnerLabels(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return hasOwnerLabels(e.Object) },
		UpdateFunc:  func(e event.UpdateEvent) bool { return hasOwnerLabels(e.ObjectOld) || hasOwnerLabels(e.ObjectNew) },
		GenericFunc: func(e event.GenericEvent) bool { return false },
	}
}

// PredicatesForMultiStatefulSet is the predicate functions for the custom Statefulset Event
// handler used for Multicluster reconciler
func PredicatesForMultiStatefulSet() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldSts := e.ObjectOld.(*appsv1.StatefulSet)
			newSts := e.ObjectNew.(*appsv1.StatefulSet)

			// check if it is owned by MultiCluster CR first
			if _, ok := newSts.Annotations[handler.MongoDBMultiResourceAnnotation]; !ok {
				return false
			}

			for _, annotation := range []string{util.AppDBMigrationReadyAnnotation, util.AppDBReverseMigrationReadyAnnotation} {
				if oldSts.Annotations[annotation] != newSts.Annotations[annotation] {
					return true
				}
			}

			for _, label := range []string{util.MongoDBMultiClusterResourceOwnerLabel, util.MongoDBOpsManagerResourceOwnerLabel, util.MongoDBResourceOwnerLabel} {
				if oldSts.Labels[label] != newSts.Labels[label] {
					return true
				}
			}

			return !reflect.DeepEqual(oldSts.Status, newSts.Status)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			_, ok := e.Object.GetAnnotations()[handler.MongoDBMultiResourceAnnotation]
			return ok
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
		CreateFunc: func(e event.CreateEvent) bool {
			return false
		},
	}
}
