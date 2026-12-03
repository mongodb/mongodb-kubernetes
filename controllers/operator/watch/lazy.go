package watch

import (
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

// LazyWatch is a controller watch on a member cluster's cache that is attached on first
// use rather than at controller setup, when the member cluster may not be registered yet.
type LazyWatch struct {
	ctrl controller.Controller
	obj  client.Object
	h    handler.TypedEventHandler[client.Object, reconcile.Request]

	mu              sync.Mutex
	attachedCluster cluster.Cluster
}

func NewLazyWatch(ctrl controller.Controller, obj client.Object, h handler.TypedEventHandler[client.Object, reconcile.Request]) *LazyWatch {
	return &LazyWatch{ctrl: ctrl, obj: obj, h: h}
}

// Ensure attaches the watch to entry's cache unless it is already attached to that
// cluster. A new cluster (e.g. after credential rotation) re-attaches, while dead sources
// from the old cluster are harmless. On a Watch error nothing is recorded, so the next
// call retries.
func (w *LazyWatch) Ensure(entry multicluster.Entry) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.attachedCluster != nil && w.attachedCluster == entry.Cluster {
		return nil
	}
	if err := w.ctrl.Watch(source.Kind(entry.Cluster.GetCache(), w.obj, w.h)); err != nil {
		return err
	}
	w.attachedCluster = entry.Cluster
	return nil
}
