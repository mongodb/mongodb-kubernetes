package watch

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	corev1 "k8s.io/api/core/v1"

	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

// watchCountingController implements controller.Controller, counting Watch calls and
// failing them with err when it is set.
type watchCountingController struct {
	reconcile.Reconciler
	watches int
	err     error
}

func (f *watchCountingController) Watch(source.TypedSource[reconcile.Request]) error {
	f.watches++
	return f.err
}

func (f *watchCountingController) Start(context.Context) error { return nil }

func (f *watchCountingController) GetLogger() logr.Logger { return logr.Discard() }

func newTestEntry() multicluster.Entry {
	c := fake.NewClientBuilder().Build()
	return multicluster.Entry{Cluster: multicluster.New(c), Client: c, ResourceName: "member-cluster"}
}

func TestLazyWatchEnsure(t *testing.T) {
	ctrl := &watchCountingController{}
	w := NewLazyWatch(ctrl, &corev1.ConfigMap{}, &handler.EnqueueRequestForObject{})
	entry := newTestEntry()

	require.NoError(t, w.Ensure(entry))
	assert.Equal(t, 1, ctrl.watches)

	// Attach-once: a repeated Ensure for the same entry does not re-attach.
	require.NoError(t, w.Ensure(entry))
	assert.Equal(t, 1, ctrl.watches)

	// A new cluster (e.g. credential rotation) re-attaches.
	require.NoError(t, w.Ensure(newTestEntry()))
	assert.Equal(t, 2, ctrl.watches)
}

func TestLazyWatchEnsureRetriesAfterError(t *testing.T) {
	ctrl := &watchCountingController{err: errors.New("watch failed")}
	w := NewLazyWatch(ctrl, &corev1.ConfigMap{}, &handler.EnqueueRequestForObject{})
	entry := newTestEntry()

	require.EqualError(t, w.Ensure(entry), "watch failed")

	ctrl.err = nil
	require.NoError(t, w.Ensure(entry))
	assert.Equal(t, 2, ctrl.watches)
}
