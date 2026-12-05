package operator

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
)

type testStateStoreOwner struct {
	name      string
	namespace string
	labels    map[string]string
}

func (o testStateStoreOwner) GetName() string { return o.name }
func (o testStateStoreOwner) GetNamespace() string {
	return o.namespace
}

func (o testStateStoreOwner) ObjectKey() client.ObjectKey {
	return types.NamespacedName{Namespace: o.namespace, Name: o.name}
}
func (o testStateStoreOwner) GetOwnerLabels() map[string]string { return o.labels }

type testDeploymentState struct {
	Replicas int `json:"replicas"`
}

func newTestStateOwner() testStateStoreOwner {
	return testStateStoreOwner{
		name:      "my-mongodb",
		namespace: "my-namespace",
		labels:    map[string]string{"app": "mongodb"},
	}
}

func testStateOwnerReferences(uid types.UID) []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion: "mongodb.com/v1",
		Kind:       "MongoDB",
		Name:       "my-mongodb",
		UID:        uid,
	}}
}

func newTestStateStore(owner testStateStoreOwner, c kubernetesClient.Client) *StateStore[testDeploymentState] {
	return NewStateStore[testDeploymentState](owner, testStateOwnerReferences("owner-uid"), c)
}

func newFakeKubeClient(objects ...client.Object) kubernetesClient.Client {
	return kubernetesClient.NewClient(fake.NewClientBuilder().WithObjects(objects...).Build())
}

func TestDeletionStateRoundTripPreservesDeploymentState(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	kubeClient := newFakeKubeClient()
	store := newTestStateStore(owner, kubeClient)

	require.NoError(t, store.WriteState(ctx, &testDeploymentState{Replicas: 3}, zap.NewNop().Sugar()))

	deletionState := &DeletionState{
		OwnerUID:     "owner-uid",
		ProcessNames: []string{"my-mongodb-0", "my-mongodb-1"},
		Hostnames:    []string{"my-mongodb-0.example.com", "my-mongodb-1.example.com"},
		ClusterNames: []string{"my-mongodb"},
	}
	require.NoError(t, store.WriteDeletionState(ctx, deletionState, zap.NewNop().Sugar()))

	// A fresh store simulates the next reconciliation after an operator restart.
	restarted := NewStateStore[testDeploymentState](owner, testStateOwnerReferences("owner-uid"), kubeClient)

	deploymentState, err := restarted.ReadState(ctx)
	require.NoError(t, err)
	require.NotNil(t, deploymentState)
	assert.Equal(t, 3, deploymentState.Replicas)

	gotDeletionState, err := restarted.ReadDeletionState(ctx)
	require.NoError(t, err)
	assert.Equal(t, deletionState, gotDeletionState)

	cm := corev1.ConfigMap{}
	require.NoError(t, kubeClient.Get(ctx, types.NamespacedName{Namespace: owner.namespace, Name: "my-mongodb-state"}, &cm))
	assert.Equal(t, owner.labels, cm.Labels)
	assert.Equal(t, testStateOwnerReferences("owner-uid"), cm.OwnerReferences)
	assert.Contains(t, cm.Data, stateKey)
	assert.Contains(t, cm.Data, deletionStateKey)
}

func TestReadDeletionStateMissingIsNotFound(t *testing.T) {
	ctx := t.Context()
	store := newTestStateStore(newTestStateOwner(), newFakeKubeClient())

	state, err := store.ReadDeletionState(ctx)
	require.Error(t, err)
	assert.True(t, apiErrors.IsNotFound(err))
	assert.Nil(t, state)
}

func TestReadDeletionStateMalformedDoesNotOverwrite(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	kubeClient := newFakeKubeClient(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "my-mongodb-state", Namespace: owner.namespace},
		Data:       map[string]string{deletionStateKey: "{not-json"},
	})
	store := newTestStateStore(owner, kubeClient)

	state, err := store.ReadDeletionState(ctx)
	require.Error(t, err)
	assert.Nil(t, state)
	assert.Contains(t, err.Error(), "cannot unmarshal")

	err = store.WriteDeletionState(ctx, &DeletionState{OwnerUID: "owner-uid"}, zap.NewNop().Sugar())
	require.Error(t, err)

	cm := corev1.ConfigMap{}
	require.NoError(t, kubeClient.Get(ctx, types.NamespacedName{Namespace: owner.namespace, Name: "my-mongodb-state"}, &cm))
	assert.Equal(t, "{not-json", cm.Data[deletionStateKey], "malformed cleanup state must not be overwritten")
}

func TestDeletionStateReadFailureIsReturned(t *testing.T) {
	ctx := t.Context()
	readErr := errors.New("simulated config map read failure")
	base := fake.NewClientBuilder().Build()
	kubeClient := kubernetesClient.NewClient(interceptor.NewClient(base, interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return readErr
		},
	}))
	store := newTestStateStore(newTestStateOwner(), kubeClient)

	state, err := store.ReadDeletionState(ctx)
	require.ErrorIs(t, err, readErr)
	assert.Nil(t, state)

	err = store.WriteDeletionState(ctx, &DeletionState{OwnerUID: "owner-uid"}, zap.NewNop().Sugar())
	require.ErrorIs(t, err, readErr)
}

func TestDeletionStateOwnerUIDMismatchIsRetained(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	kubeClient := newFakeKubeClient()
	original := &DeletionState{OwnerUID: "owner-uid", ProcessNames: []string{"my-mongodb-0"}}
	require.NoError(t, newTestStateStore(owner, kubeClient).WriteDeletionState(ctx, original, zap.NewNop().Sugar()))

	replacementStore := NewStateStore[testDeploymentState](owner, testStateOwnerReferences("new-owner-uid"), kubeClient)

	state, err := replacementStore.ReadDeletionState(ctx)
	require.Error(t, err)
	assert.Nil(t, state)
	assert.Contains(t, err.Error(), "owner UID")

	err = replacementStore.WriteDeletionState(ctx, &DeletionState{OwnerUID: "new-owner-uid"}, zap.NewNop().Sugar())
	require.Error(t, err)

	got, err := newTestStateStore(owner, kubeClient).ReadDeletionState(ctx)
	require.NoError(t, err)
	assert.Equal(t, original, got, "snapshot from a different owner must be retained")
}

func TestWriteStateAdoptingNewIncarnationDropsPreviousDeletionSnapshot(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	kubeClient := newFakeKubeClient()
	log := zap.NewNop().Sugar()

	// The deleted CR captured its snapshot before cleanup, then was re-created before the state
	// ConfigMap was garbage collected.
	oldStore := NewStateStore[testDeploymentState](owner, testStateOwnerReferences("old-incarnation"), kubeClient)
	require.NoError(t, oldStore.WriteState(ctx, &testDeploymentState{Replicas: 3}, log))
	require.NoError(t, oldStore.WriteDeletionState(ctx,
		&DeletionState{OwnerUID: "old-incarnation", ProcessNames: []string{"old-0"}}, log))

	// The new incarnation adopts the surviving ConfigMap during a normal reconcile.
	newStore := NewStateStore[testDeploymentState](owner, testStateOwnerReferences("new-incarnation"), kubeClient)
	adopted, err := newStore.ReadState(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, adopted.Replicas)
	require.NoError(t, newStore.WriteState(ctx, &testDeploymentState{Replicas: 4}, log))

	_, err = NewStateStore[testDeploymentState](owner, testStateOwnerReferences("new-incarnation"), kubeClient).ReadDeletionState(ctx)
	require.Error(t, err, "the previous incarnation's snapshot must not survive adoption")
	require.True(t, apiErrors.IsNotFound(err), "the stale snapshot is removed, not reported as an ownership error: %v", err)

	// The new incarnation can capture and finalize its own snapshot.
	newSnapshot := &DeletionState{OwnerUID: "new-incarnation", ProcessNames: []string{"new-0"}}
	require.NoError(t, newStore.WriteDeletionState(ctx, newSnapshot, log))
	got, err := NewStateStore[testDeploymentState](owner, testStateOwnerReferences("new-incarnation"), kubeClient).ReadDeletionState(ctx)
	require.NoError(t, err)
	assert.Equal(t, newSnapshot, got)
}

func TestWriteStateAdoptingNewIncarnationDropsMalformedPreviousSnapshot(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	log := zap.NewNop().Sugar()
	oldOwnerReferences := testStateOwnerReferences("old-incarnation")
	// A malformed snapshot cannot name its owner. The ConfigMap's owner reference still proves
	// that it belongs to a previous incarnation, so the new incarnation must not inherit it.
	adopted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "my-mongodb-state",
			Namespace:       owner.namespace,
			OwnerReferences: oldOwnerReferences,
		},
		Data: map[string]string{
			stateKey:         `{"replicas":3}`,
			deletionStateKey: "{not-json",
		},
	}
	kubeClient := newFakeKubeClient(adopted)

	newStore := NewStateStore[testDeploymentState](owner, testStateOwnerReferences("new-incarnation"), kubeClient)
	require.NoError(t, newStore.WriteState(ctx, &testDeploymentState{Replicas: 4}, log))

	updated := &corev1.ConfigMap{}
	require.NoError(t, kubeClient.Get(ctx, types.NamespacedName{Namespace: owner.namespace, Name: "my-mongodb-state"}, updated))
	assert.NotContains(t, updated.Data, deletionStateKey)
	_, err := newStore.ReadDeletionState(ctx)
	require.True(t, apiErrors.IsNotFound(err), "the malformed snapshot from the previous incarnation is gone: %v", err)
}

func TestWriteStateRefusesUnprovenForeignStateConfigMapOwnership(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	log := zap.NewNop().Sugar()
	cmKey := types.NamespacedName{Namespace: owner.namespace, Name: "my-mongodb-state"}
	activeSnapshot := `{"ownerUID":"live-om-uid","processNames":["om-0"]}`
	oldSameIdentity := testStateOwnerReferences("old-incarnation")[0]

	tests := []struct {
		name            string
		ownerReferences []metav1.OwnerReference
		deletion        string
		withoutSnapshot bool
		wantCollision   bool
	}{
		{
			name: "live same-name different-kind owner with an active snapshot",
			ownerReferences: []metav1.OwnerReference{{
				APIVersion: "mongodb.com/v1", Kind: "MongoDBOpsManager", Name: "my-mongodb", UID: "live-om-uid",
			}},
			deletion:      activeSnapshot,
			wantCollision: true,
		},
		{
			name: "malformed snapshot owned by a foreign kind",
			ownerReferences: []metav1.OwnerReference{{
				APIVersion: "mongodb.com/v1", Kind: "MongoDBOpsManager", Name: "my-mongodb", UID: "live-om-uid",
			}},
			deletion:      "{not-json",
			wantCollision: true,
		},
		{
			name:            "active snapshot without any previous owner evidence",
			ownerReferences: nil,
			deletion:        activeSnapshot,
			wantCollision:   true,
		},
		{
			name: "foreign owner without a deletion snapshot",
			ownerReferences: []metav1.OwnerReference{{
				APIVersion: "mongodb.com/v1", Kind: "MongoDBOpsManager", Name: "my-mongodb", UID: "live-om-uid",
			}},
			withoutSnapshot: true,
			wantCollision:   true,
		},
		{
			name: "previous same-kind incarnation plus an unrelated co-owner",
			ownerReferences: []metav1.OwnerReference{
				{APIVersion: "example.com/v1", Kind: "BackupPolicy", Name: "shared-policy", UID: "co-owner-uid"},
				oldSameIdentity,
			},
			deletion:      `{"ownerUID":"old-incarnation","processNames":["old-0"]}`,
			wantCollision: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string]string{stateKey: `{"replicas":3}`}
			if !tc.withoutSnapshot {
				data[deletionStateKey] = tc.deletion
			}
			original := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: cmKey.Name, Namespace: cmKey.Namespace, OwnerReferences: tc.ownerReferences},
				Data:       data,
			}
			kubeClient := newFakeKubeClient(original)
			store := NewStateStore[testDeploymentState](owner, testStateOwnerReferences("new-incarnation"), kubeClient)

			err := store.WriteState(ctx, &testDeploymentState{Replicas: 4}, log)
			updated := &corev1.ConfigMap{}
			require.NoError(t, kubeClient.Get(ctx, cmKey, updated))

			if tc.wantCollision {
				require.ErrorContains(t, err, "cannot be attributed")
				assert.Equal(t, original.Data, updated.Data, "foreign data must be preserved")
				assert.Equal(t, tc.ownerReferences, updated.OwnerReferences, "foreign owner references must be preserved")
				return
			}

			require.NoError(t, err)
			assert.NotContains(t, updated.Data, deletionStateKey, "the previous incarnation's snapshot is dropped")
			assert.JSONEq(t, `{"replicas":4}`, updated.Data[stateKey])
			assert.ElementsMatch(t, []metav1.OwnerReference{
				testStateOwnerReferences("new-incarnation")[0],
				{APIVersion: "example.com/v1", Kind: "BackupPolicy", Name: "shared-policy", UID: "co-owner-uid"},
			}, updated.OwnerReferences, "co-owners survive while the old incarnation is replaced")
			for _, ref := range updated.OwnerReferences {
				assert.NotEqual(t, "old-incarnation", string(ref.UID))
			}
		})
	}
}

func TestWriteStateAcceptsSameIdentityOwnerReferenceWithoutUID(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	// Test fixtures and legacy ConfigMaps can carry an owner reference without a UID. The logical
	// identity still matches, so a normal state write may proceed; no prior-incarnation UID exists.
	legacyReference := testStateOwnerReferences("")[0]
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "my-mongodb-state",
			Namespace:       owner.namespace,
			OwnerReferences: []metav1.OwnerReference{legacyReference},
		},
		Data: map[string]string{stateKey: `{"replicas":3}`},
	}
	kubeClient := newFakeKubeClient(existing)

	store := NewStateStore[testDeploymentState](owner, testStateOwnerReferences(""), kubeClient)
	require.NoError(t, store.WriteState(ctx, &testDeploymentState{Replicas: 4}, zap.NewNop().Sugar()))

	updated := &corev1.ConfigMap{}
	require.NoError(t, kubeClient.Get(ctx, types.NamespacedName{Namespace: owner.namespace, Name: "my-mongodb-state"}, updated))
	assert.JSONEq(t, `{"replicas":4}`, updated.Data[stateKey])
}

func TestDeletionStateSnapshotIsImmutable(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	kubeClient := newFakeKubeClient()
	store := newTestStateStore(owner, kubeClient)
	original := &DeletionState{OwnerUID: "owner-uid", ProcessNames: []string{"my-mongodb-0"}}
	require.NoError(t, store.WriteDeletionState(ctx, original, zap.NewNop().Sugar()))

	require.NoError(t, store.WriteDeletionState(ctx,
		&DeletionState{OwnerUID: "owner-uid", ProcessNames: []string{"replacement"}}, zap.NewNop().Sugar()))

	// A deployment-state write from a fresh store must not drop the snapshot. The fresh store has
	// no pre-populated cache, so this verifies the state persisted in the ConfigMap rather than
	// reusing the writer's in-memory data.
	require.NoError(t, newTestStateStore(owner, kubeClient).WriteState(ctx, &testDeploymentState{Replicas: 5}, zap.NewNop().Sugar()))

	got, err := newTestStateStore(owner, kubeClient).ReadDeletionState(ctx)
	require.NoError(t, err, "the existing snapshot must survive a state write from a fresh store")
	assert.Equal(t, original, got)
}

func TestWriteStateAfterDeletionStateWriteRetainsSnapshot(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	kubeClient := newFakeKubeClient()
	store := newTestStateStore(owner, kubeClient)
	deletionState := &DeletionState{OwnerUID: "owner-uid", ProcessNames: []string{"my-mongodb-0"}}

	require.NoError(t, store.WriteState(ctx, &testDeploymentState{Replicas: 3}, zap.NewNop().Sugar()))
	require.NoError(t, store.WriteDeletionState(ctx, deletionState, zap.NewNop().Sugar()))
	require.NoError(t, store.WriteState(ctx, &testDeploymentState{Replicas: 4}, zap.NewNop().Sugar()))

	restarted := newTestStateStore(owner, kubeClient)
	gotDeletionState, err := restarted.ReadDeletionState(ctx)
	require.NoError(t, err, "a subsequent deployment-state write must retain the deletion snapshot")
	assert.Equal(t, deletionState, gotDeletionState)

	gotDeploymentState, err := restarted.ReadState(ctx)
	require.NoError(t, err)
	assert.Equal(t, 4, gotDeploymentState.Replicas)
}

func TestWriteStateAfterReadingDeletionStateRetainsSnapshot(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	kubeClient := newFakeKubeClient()
	deletionState := &DeletionState{OwnerUID: "owner-uid", ProcessNames: []string{"my-mongodb-0"}}

	writer := newTestStateStore(owner, kubeClient)
	require.NoError(t, writer.WriteState(ctx, &testDeploymentState{Replicas: 3}, zap.NewNop().Sugar()))
	require.NoError(t, writer.WriteDeletionState(ctx, deletionState, zap.NewNop().Sugar()))

	reader := newTestStateStore(owner, kubeClient)
	gotDeletionState, err := reader.ReadDeletionState(ctx)
	require.NoError(t, err)
	assert.Equal(t, deletionState, gotDeletionState)

	require.NoError(t, reader.WriteState(ctx, &testDeploymentState{Replicas: 4}, zap.NewNop().Sugar()))

	restarted := newTestStateStore(owner, kubeClient)
	gotDeletionState, err = restarted.ReadDeletionState(ctx)
	require.NoError(t, err, "reading the existing snapshot must synchronize the store cache")
	assert.Equal(t, deletionState, gotDeletionState)
}

func TestDeletionStateRequiresCurrentOwnerUID(t *testing.T) {
	ctx := t.Context()
	store := NewStateStore[testDeploymentState](newTestStateOwner(), nil, newFakeKubeClient())

	state, err := store.ReadDeletionState(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "current owner UID")
	assert.Nil(t, state)

	err = store.WriteDeletionState(ctx, &DeletionState{OwnerUID: "owner-uid"}, zap.NewNop().Sugar())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "current owner UID")
}

func TestDeletionStatePreservesExistingConfigMapMetadataAndResourceVersion(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	currentOwnerReferences := testStateOwnerReferences("owner-uid")
	extraOwnerReference := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other-uid"}
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "my-mongodb-state",
			Namespace:       owner.namespace,
			ResourceVersion: "5",
			Labels:          map[string]string{"existing": "label"},
			Annotations:     map[string]string{"existing": "annotation"},
			OwnerReferences: []metav1.OwnerReference{currentOwnerReferences[0], extraOwnerReference},
		},
		Data: map[string]string{stateKey: `{"replicas":3}`},
	}

	base := fake.NewClientBuilder().WithObjects(existing).Build()
	before := &corev1.ConfigMap{}
	require.NoError(t, base.Get(ctx, types.NamespacedName{Namespace: owner.namespace, Name: "my-mongodb-state"}, before))
	require.NotEmpty(t, before.ResourceVersion)

	var updatedResourceVersion string
	kubeClient := kubernetesClient.NewClient(interceptor.NewClient(base, interceptor.Funcs{
		Update: func(ctx context.Context, _ client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updatedResourceVersion = obj.GetResourceVersion()
			return base.Update(ctx, obj, opts...)
		},
	}))
	store := NewStateStore[testDeploymentState](owner, currentOwnerReferences, kubeClient)

	require.NoError(t, store.WriteDeletionState(ctx, &DeletionState{OwnerUID: "owner-uid"}, zap.NewNop().Sugar()))

	assert.Equal(t, before.ResourceVersion, updatedResourceVersion, "the fetched resource version must be preserved")

	after := &corev1.ConfigMap{}
	require.NoError(t, base.Get(ctx, types.NamespacedName{Namespace: owner.namespace, Name: "my-mongodb-state"}, after))
	assert.Equal(t, map[string]string{"existing": "label"}, after.Labels, "existing labels must be preserved")
	assert.Equal(t, map[string]string{"existing": "annotation"}, after.Annotations, "existing annotations must be preserved")
	assert.Equal(t, []metav1.OwnerReference{currentOwnerReferences[0], extraOwnerReference}, after.OwnerReferences,
		"existing ownership including additional owner references must be preserved")
	assert.Equal(t, `{"replicas":3}`, after.Data[stateKey])
	assert.Contains(t, after.Data, deletionStateKey)
}

func TestWriteDeletionStateRejectsOlderOwnerWithoutSnapshot(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	oldOwnerReferences := testStateOwnerReferences("old-owner-uid")
	kubeClient := newFakeKubeClient(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "my-mongodb-state",
			Namespace:       owner.namespace,
			OwnerReferences: oldOwnerReferences,
		},
		Data: map[string]string{stateKey: `{"replicas":3}`},
	})
	store := NewStateStore[testDeploymentState](owner, testStateOwnerReferences("owner-uid"), kubeClient)

	state, err := store.ReadDeletionState(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "owner UID")
	assert.Nil(t, state)

	err = store.WriteDeletionState(ctx, &DeletionState{OwnerUID: "owner-uid"}, zap.NewNop().Sugar())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "owner UID")

	cm := corev1.ConfigMap{}
	require.NoError(t, kubeClient.Get(ctx, types.NamespacedName{Namespace: owner.namespace, Name: "my-mongodb-state"}, &cm))
	assert.Equal(t, oldOwnerReferences, cm.OwnerReferences, "an older owner must not be reparented")
	assert.NotContains(t, cm.Data, deletionStateKey)
}

func TestWriteDeletionStateRetriesWhenInterveningWriterAddsSnapshot(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	ownerReferences := testStateOwnerReferences("owner-uid")
	base := fake.NewClientBuilder().WithObjects(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "my-mongodb-state",
			Namespace:       owner.namespace,
			OwnerReferences: ownerReferences,
		},
		Data: map[string]string{stateKey: `{"replicas":3}`},
	}).Build()

	injected := false
	kubeClient := kubernetesClient.NewClient(interceptor.NewClient(base, interceptor.Funcs{
		Update: func(ctx context.Context, _ client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if !injected {
				injected = true
				competing := &corev1.ConfigMap{}
				if err := base.Get(ctx, types.NamespacedName{Namespace: owner.namespace, Name: "my-mongodb-state"}, competing); err != nil {
					return err
				}
				competing.Data[deletionStateKey] = `{"ownerUID":"owner-uid","processNames":["winner"]}`
				if err := base.Update(ctx, competing); err != nil {
					return err
				}
				return apiErrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, competing.Name, errors.New("intervening writer"))
			}
			return base.Update(ctx, obj, opts...)
		},
	}))
	store := NewStateStore[testDeploymentState](owner, ownerReferences, kubeClient)

	err := store.WriteDeletionState(ctx, &DeletionState{OwnerUID: "owner-uid", ProcessNames: []string{"loser"}}, zap.NewNop().Sugar())
	require.NoError(t, err)

	// Write deployment state before reading the snapshot again: only the conflict-retry path can
	// have synchronized the cache to the intervening writer's snapshot, because no
	// ReadDeletionState call can mask a missing synchronization.
	require.NoError(t, store.WriteState(ctx, &testDeploymentState{Replicas: 4}, zap.NewNop().Sugar()))
	got, err := NewStateStore[testDeploymentState](owner, ownerReferences, kubeClient).ReadDeletionState(ctx)
	require.NoError(t, err, "the conflict-retry path must synchronize the store cache")
	assert.Equal(t, []string{"winner"}, got.ProcessNames, "an intervening writer's snapshot must win")
}

func TestWriteDeletionStateRetriesWhenInterveningWriterCreatesConfigMap(t *testing.T) {
	ctx := t.Context()
	owner := newTestStateOwner()
	ownerReferences := testStateOwnerReferences("owner-uid")
	base := fake.NewClientBuilder().Build()

	injected := false
	kubeClient := kubernetesClient.NewClient(interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, _ client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if !injected {
				injected = true
				competing := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:            "my-mongodb-state",
						Namespace:       owner.namespace,
						OwnerReferences: ownerReferences,
					},
					Data: map[string]string{deletionStateKey: `{"ownerUID":"owner-uid","processNames":["winner"]}`},
				}
				if err := base.Create(ctx, competing); err != nil {
					return err
				}
				return apiErrors.NewAlreadyExists(schema.GroupResource{Resource: "configmaps"}, competing.Name)
			}
			return base.Create(ctx, obj, opts...)
		},
	}))
	store := NewStateStore[testDeploymentState](owner, ownerReferences, kubeClient)

	err := store.WriteDeletionState(ctx, &DeletionState{OwnerUID: "owner-uid", ProcessNames: []string{"loser"}}, zap.NewNop().Sugar())
	require.NoError(t, err)

	// As above, write deployment state before reading the snapshot again so an exclusively created
	// competing snapshot only survives through the conflict-retry path's cache synchronization.
	require.NoError(t, store.WriteState(ctx, &testDeploymentState{Replicas: 4}, zap.NewNop().Sugar()))
	got, err := NewStateStore[testDeploymentState](owner, ownerReferences, kubeClient).ReadDeletionState(ctx)
	require.NoError(t, err, "the create-conflict retry path must synchronize the store cache")
	assert.Equal(t, []string{"winner"}, got.ProcessNames, "an exclusively-created competing snapshot must win")
}

func TestWriteDeletionStateRequiresOwnerUID(t *testing.T) {
	ctx := t.Context()
	store := newTestStateStore(newTestStateOwner(), newFakeKubeClient())

	err := store.WriteDeletionState(ctx, &DeletionState{ProcessNames: []string{"my-mongodb-0"}}, zap.NewNop().Sugar())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "owner UID")
}
