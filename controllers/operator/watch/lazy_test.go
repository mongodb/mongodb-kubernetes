package watch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	corev1 "k8s.io/api/core/v1"

	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

// startingController implements controller.Controller like a started controller: Watch
// starts the source right away. It counts Watch calls and fails them with err when set.
type startingController struct {
	reconcile.Reconciler
	ctx     context.Context
	queue   workqueue.TypedRateLimitingInterface[reconcile.Request]
	watches int
	err     error
}

func newStartingController(t *testing.T) *startingController {
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	t.Cleanup(q.ShutDown)
	return &startingController{ctx: t.Context(), queue: q}
}

func (f *startingController) Watch(src source.TypedSource[reconcile.Request]) error {
	f.watches++
	if f.err != nil {
		return f.err
	}
	return src.Start(f.ctx, f.queue)
}

func (f *startingController) Start(context.Context) error { return nil }

func (f *startingController) GetLogger() logr.Logger { return logr.Discard() }

func newTestEntry(c cache.Cache) multicluster.Entry {
	kubeClient := fake.NewClientBuilder().Build()
	return multicluster.Entry{Cluster: multicluster.NewWithCache(kubeClient, c), Client: kubeClient, ResourceName: "member-cluster"}
}

// blockingCache never hands out an informer, like a real cache whose informer can't sync
// (e.g. missing RBAC): GetInformer blocks until ctx is done and reports that on released.
type blockingCache struct {
	informertest.FakeInformers
	released chan struct{}
}

func (c *blockingCache) GetInformer(ctx context.Context, _ client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	<-ctx.Done()
	close(c.released)
	return nil, ctx.Err()
}

func TestLazyWatchEnsure(t *testing.T) {
	ctx := t.Context()
	ctrl := newStartingController(t)
	w := NewLazyWatch(ctrl, &corev1.ConfigMap{}, &handler.EnqueueRequestForObject{})
	entry := newTestEntry(&informertest.FakeInformers{})

	require.NoError(t, w.Ensure(ctx, entry))
	assert.Equal(t, 1, ctrl.watches)

	// Attach-once: a repeated Ensure for the same entry does not re-attach.
	require.NoError(t, w.Ensure(ctx, entry))
	assert.Equal(t, 1, ctrl.watches)

	// A new cluster (e.g. credential rotation) re-attaches.
	require.NoError(t, w.Ensure(ctx, newTestEntry(&informertest.FakeInformers{})))
	assert.Equal(t, 2, ctrl.watches)
}

func TestLazyWatchEnsureRetriesAfterWatchError(t *testing.T) {
	ctx := t.Context()
	ctrl := newStartingController(t)
	ctrl.err = errors.New("watch failed")
	w := NewLazyWatch(ctrl, &corev1.ConfigMap{}, &handler.EnqueueRequestForObject{})
	entry := newTestEntry(&informertest.FakeInformers{})

	require.EqualError(t, w.Ensure(ctx, entry), "watch failed")

	ctrl.err = nil
	require.NoError(t, w.Ensure(ctx, entry))
	assert.Equal(t, 2, ctrl.watches)
}

func TestLazyWatchEnsureSyncTimeoutReleasesSource(t *testing.T) {
	ctx := t.Context()
	ctrl := newStartingController(t)
	w := NewLazyWatch(ctrl, &corev1.ConfigMap{}, &handler.EnqueueRequestForObject{})
	w.syncTimeout = 10 * time.Millisecond
	blocking := &blockingCache{released: make(chan struct{})}
	entry := newTestEntry(blocking)

	require.ErrorContains(t, w.Ensure(ctx, entry), "waiting for the *v1.ConfigMap watch to sync")
	// The source's informer lookup is cancelled rather than left blocked for the
	// controller's lifetime.
	select {
	case <-blocking.released:
	case <-time.After(5 * time.Second):
		t.Fatal("the source kept waiting for the informer after the sync timeout")
	}

	// Nothing was recorded, so the next call retries.
	ctrl.err = errors.New("watch failed")
	require.EqualError(t, w.Ensure(ctx, entry), "watch failed")
	assert.Equal(t, 2, ctrl.watches)
}

func TestLazyWatchEnsureCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	ctrl := newStartingController(t)
	w := NewLazyWatch(ctrl, &corev1.ConfigMap{}, &handler.EnqueueRequestForObject{})
	entry := newTestEntry(&blockingCache{released: make(chan struct{})})
	cancel()

	require.ErrorIs(t, w.Ensure(ctx, entry), context.Canceled)
	assert.Nil(t, w.attachedCluster)
}
