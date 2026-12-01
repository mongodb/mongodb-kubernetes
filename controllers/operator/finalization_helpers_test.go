package operator

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/xerrors"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

func TestDeleteOwnedClusterResourcesForFinalization(t *testing.T) {
	ctx := t.Context()

	fixtureObjects := func(owner *mdbv1.MongoDB) []client.Object {
		ownedMeta := func(name string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Name: name, Namespace: owner.Namespace, Labels: owner.GetOwnerLabels()}
		}
		return []client.Object{
			&corev1.Service{ObjectMeta: ownedMeta("owned-service")},
			&appsv1.StatefulSet{ObjectMeta: ownedMeta("owned-statefulset")},
			&corev1.ConfigMap{ObjectMeta: ownedMeta("owned-configmap")},
			&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:            owner.Name + "-state",
					Namespace:       owner.Namespace,
					Labels:          owner.GetOwnerLabels(),
					OwnerReferences: kube.BaseOwnerReference(owner),
				},
				Data: map[string]string{"state": `{"replicas":3}`},
			},
			&corev1.Secret{ObjectMeta: ownedMeta("owned-secret")},
			&corev1.PersistentVolumeClaim{ObjectMeta: ownedMeta("owned-pvc")},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name:      "other-owner-service",
				Namespace: owner.Namespace,
				Labels:    map[string]string{"app": "someone-else"},
			}},
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name:      "other-namespace-service",
				Namespace: "other-namespace",
				Labels:    owner.GetOwnerLabels(),
			}},
		}
	}
	newOwner := func() *mdbv1.MongoDB {
		return DefaultReplicaSetBuilder().SetName("sweep-owner").Build()
	}

	t.Run("removes the existing kind and selector scope and preserves PVCs and foreign resources", func(t *testing.T) {
		owner := newOwner()
		c := mock.NewEmptyFakeClientBuilder().WithObjects(fixtureObjects(owner)...).Build()

		pending, err := deleteOwnedClusterResourcesForFinalization(ctx, kubernetesClient.NewClient(c), "member-a", owner, zap.S())
		require.NoError(t, err)
		assert.False(t, pending)

		for _, object := range []client.Object{
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "owned-service", Namespace: owner.Namespace}},
			&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "owned-statefulset", Namespace: owner.Namespace}},
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "owned-configmap", Namespace: owner.Namespace}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "owned-secret", Namespace: owner.Namespace}},
		} {
			err := c.Get(ctx, client.ObjectKeyFromObject(object), object)
			assert.True(t, apiErrors.IsNotFound(err), "%T %s must be removed", object, object.GetName())
		}

		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: "owned-pvc"}, &corev1.PersistentVolumeClaim{}), "PVCs are never deleted")
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: "other-owner-service"}, &corev1.Service{}), "nonmatching labels are preserved")
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "other-namespace", Name: "other-namespace-service"}, &corev1.Service{}), "other namespaces are preserved")

		stateConfigMap := &corev1.ConfigMap{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: owner.Name + "-state"}, stateConfigMap),
			"the central StateStore ConfigMap must survive a member-cluster sweep")
		assert.Equal(t, `{"replicas":3}`, stateConfigMap.Data["state"], "normal deployment state must be preserved")
	})

	t.Run("protected state ConfigMap alone does not report pending", func(t *testing.T) {
		owner := newOwner()
		stateConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:            owner.Name + "-state",
				Namespace:       owner.Namespace,
				Labels:          owner.GetOwnerLabels(),
				OwnerReferences: kube.BaseOwnerReference(owner),
			},
			Data: map[string]string{"state": `{"replicas":3}`},
		}
		c := mock.NewEmptyFakeClientBuilder().WithObjects(stateConfigMap).Build()

		pending, err := deleteOwnedClusterResourcesForFinalization(ctx, kubernetesClient.NewClient(c), "central-member", owner, zap.S())
		require.NoError(t, err)
		assert.False(t, pending, "the protected state ConfigMap must not make finalization pending forever")

		stored := &corev1.ConfigMap{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: stateConfigMap.Name}, stored))
		assert.Equal(t, stateConfigMap.Data, stored.Data)
	})

	t.Run("reports pending when a selected object is held by a finalizer", func(t *testing.T) {
		owner := newOwner()
		objects := fixtureObjects(owner)
		held := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
			Name:       "held-service",
			Namespace:  owner.Namespace,
			Labels:     owner.GetOwnerLabels(),
			Finalizers: []string{"example.com/hold"},
		}}
		c := mock.NewEmptyFakeClientBuilder().WithObjects(append(objects, held)...).Build()

		pending, err := deleteOwnedClusterResourcesForFinalization(ctx, kubernetesClient.NewClient(c), "member-a", owner, zap.S())
		require.NoError(t, err)
		assert.True(t, pending, "selected objects still present after the delete request must report pending")

		heldAfter := &corev1.Service{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: held.Name}, heldAfter))
		assert.False(t, heldAfter.DeletionTimestamp.IsZero(), "the delete request must have been issued")
	})

	t.Run("aggregates per-kind failures and still sweeps the remaining kinds", func(t *testing.T) {
		owner := newOwner()
		c := mock.NewEmptyFakeClientBuilder().
			WithObjects(fixtureObjects(owner)...).
			WithInterceptorFuncs(interceptor.Funcs{
				DeleteAllOf: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteAllOfOption) error {
					if _, ok := obj.(*corev1.Secret); ok {
						return xerrors.New("injected secret sweep failure")
					}
					return c.DeleteAllOf(ctx, obj, opts...)
				},
			}).
			Build()

		pending, err := deleteOwnedClusterResourcesForFinalization(ctx, kubernetesClient.NewClient(c), "member-a", owner, zap.S())
		require.ErrorContains(t, err, "injected secret sweep failure")
		assert.True(t, pending, "a failed delete leaves a selected object behind")

		assert.True(t, apiErrors.IsNotFound(c.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: "owned-service"}, &corev1.Service{})),
			"other kinds must still be swept after one kind fails")
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: owner.Namespace, Name: "owned-secret"}, &corev1.Secret{}))
	})
}

// The shared finalizer writes patch only the finalizer list: a full Update would send zero-valued
// spec fields such as members=0 as absent, and an unrelated finalizer must survive.
func TestEnsureAndRemoveFinalizer(t *testing.T) {
	ctx := context.Background()
	newMDB := func() *mdbv1.MongoDB {
		rs := DefaultReplicaSetBuilder().SetName("finalizer-helpers").Build()
		rs.Finalizers = []string{"example.com/unrelated"}
		return rs
	}

	t.Run("adds and removes only this finalizer and is idempotent", func(t *testing.T) {
		rs := newMDB()
		patches := 0
		c := mock.NewEmptyFakeClientBuilder().WithObjects(rs).WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patches++
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()
		stored := &mdbv1.MongoDB{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rs), stored))

		require.NoError(t, ensureFinalizerOn(ctx, c, stored, util.MongoDBFinalizer, zap.S()))
		require.NoError(t, ensureFinalizerOn(ctx, c, stored, util.MongoDBFinalizer, zap.S()))
		assert.Equal(t, 1, patches, "a finalizer that is already present must not be written again")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rs), stored))
		assert.ElementsMatch(t, []string{"example.com/unrelated", util.MongoDBFinalizer}, stored.Finalizers)

		require.NoError(t, removeFinalizerFrom(ctx, c, stored, util.MongoDBFinalizer, zap.S()))
		require.NoError(t, removeFinalizerFrom(ctx, c, stored, util.MongoDBFinalizer, zap.S()))
		assert.Equal(t, 2, patches, "a finalizer that is already gone must not be written again")
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rs), stored))
		assert.Equal(t, []string{"example.com/unrelated"}, stored.Finalizers)
	})

	t.Run("keeps zero-valued spec fields", func(t *testing.T) {
		rs := newMDB()
		rs.Spec.Members = 0
		c := mock.NewEmptyFakeClientBuilder().WithObjects(rs).Build()
		stored := &mdbv1.MongoDB{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rs), stored))

		require.NoError(t, ensureFinalizerOn(ctx, c, stored, util.MongoDBFinalizer, zap.S()))
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rs), stored))
		assert.Zero(t, stored.Spec.Members)
		assert.Equal(t, rs.Spec.Version, stored.Spec.Version)
	})

	t.Run("a concurrent metadata write surfaces as a conflict", func(t *testing.T) {
		rs := newMDB()
		c := mock.NewEmptyFakeClientBuilder().WithObjects(rs).Build()
		stale := &mdbv1.MongoDB{}
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rs), stale))

		concurrent := stale.DeepCopy()
		concurrent.Annotations = map[string]string{"example.com/concurrent": "write"}
		require.NoError(t, c.Update(ctx, concurrent))

		err := ensureFinalizerOn(ctx, c, stale, util.MongoDBFinalizer, zap.S())
		require.Error(t, err)
		assert.True(t, apiErrors.IsConflict(xerrors.Unwrap(err)) || apiErrors.IsConflict(err), "got %v", err)

		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(rs), stale))
		assert.NotContains(t, stale.Finalizers, util.MongoDBFinalizer)
	})
}

var _ = fmt.Sprintf
