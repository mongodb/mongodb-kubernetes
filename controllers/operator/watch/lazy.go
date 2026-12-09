package watch

import (
	"context"
	"fmt"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

const defaultLazyWatchSyncTimeout = 30 * time.Second

// LazyWatch is a controller watch on a member cluster's cache that is attached on first
// use rather than at controller setup, when the member cluster may not be registered yet.
type LazyWatch struct {
	ctrl        controller.Controller
	obj         client.Object
	h           handler.TypedEventHandler[client.Object, reconcile.Request]
	syncTimeout time.Duration

	mu              sync.Mutex
	attachedCluster cluster.Cluster
}

func NewLazyWatch(ctrl controller.Controller, obj client.Object, h handler.TypedEventHandler[client.Object, reconcile.Request]) *LazyWatch {
	return &LazyWatch{ctrl: ctrl, obj: obj, h: h, syncTimeout: defaultLazyWatchSyncTimeout}
}

// Ensure attaches the watch to entry's cache unless it is already attached to that
// cluster, and waits for it to sync. A new cluster (e.g. after credential rotation)
// re-attaches, while sources from the old, stopped cluster are released. On an error
// nothing is recorded, so the next call retries. It must be called after the controller
// has started (e.g. from Reconcile).
//
// The bounded wait matters when the watch can't sync (e.g. RBAC revoked right before the
// first attach): timing out cancels the source's start, so it doesn't stay blocked on the
// controller's lifetime, keeping the member cluster's cache in memory.
func (w *LazyWatch) Ensure(ctx context.Context, entry multicluster.Entry) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.attachedCluster != nil && w.attachedCluster == entry.Cluster {
		return nil
	}
	src := source.Kind(entry.Cluster.GetCache(), w.obj, w.h)
	if err := w.ctrl.Watch(src); err != nil {
		return err
	}
	syncCtx, cancel := context.WithTimeout(ctx, w.syncTimeout)
	defer cancel()
	if err := src.WaitForSync(syncCtx); err != nil {
		return fmt.Errorf("waiting for the %T watch to sync: %w", w.obj, err)
	}
	// WaitForSync returns nil when ctx is cancelled.
	if err := ctx.Err(); err != nil {
		return err
	}
	w.attachedCluster = entry.Cluster
	return nil
}
