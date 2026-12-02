package featuregate

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

var testRequirement = RBACRequirement{Group: "mongodb.com", Resource: "clustermongodbroles", Verbs: []string{"get", "list", "watch"}}

// ssarClient returns a fake client whose SelfSubjectAccessReview creates are answered
// according to the allowed flag, or fail with createErr when it is non-nil; probes counts
// the SSAR requests seen. The client is wrapped in a pointer type so multicluster.Entry
// values holding it stay comparable.
func ssarClient(allowed *atomic.Bool, probes *atomic.Int32, createErr error) client.Client {
	scheme := runtime.NewScheme()
	if err := authorizationv1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			review, ok := obj.(*authorizationv1.SelfSubjectAccessReview)
			if !ok {
				return nil
			}
			probes.Add(1)
			if createErr != nil {
				return createErr
			}
			review.Status.Allowed = allowed.Load()
			return nil
		},
	}).Build()
	return &pointerClient{Client: c}
}

type pointerClient struct {
	client.Client
}

func entryWithClient(c client.Client) multicluster.Entry {
	return multicluster.Entry{Cluster: multicluster.New(c), Client: c, ResourceName: "member-cluster"}
}

func isEnabled(ctx context.Context, gate *RBACGate) bool {
	enabled, _ := gate.Enabled(ctx)
	return enabled
}

func TestRBACGateDisabledReasons(t *testing.T) {
	tests := []struct {
		name           string
		gateCluster    string
		entryCluster   string
		createErr      error
		expectedReason string
		expectedProbes int32
	}{
		{
			name:           "empty cluster name",
			gateCluster:    "",
			entryCluster:   "",
			expectedReason: "no member cluster name is configured",
		},
		{
			name:           "member cluster not registered",
			gateCluster:    "member",
			entryCluster:   "other",
			expectedReason: `member cluster "member" is not registered`,
		},
		{
			name:           "SSAR create fails",
			gateCluster:    "member",
			entryCluster:   "member",
			createErr:      errors.New("connection refused"),
			expectedReason: `could not check whether the ServiceAccount on member cluster "member" may get clustermongodbroles.mongodb.com: connection refused`,
			expectedProbes: 1,
		},
		{
			// The probe stops at the first denied verb.
			name:           "SSAR denies",
			gateCluster:    "member",
			entryCluster:   "member",
			expectedReason: `the ServiceAccount on member cluster "member" is not allowed to get clustermongodbroles.mongodb.com`,
			expectedProbes: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			provider := multicluster.NewProvider()
			gate := NewRBACGate(ctx, tc.gateCluster, provider, testRequirement, zap.S())

			var allowed atomic.Bool
			var probes atomic.Int32
			provider.Set(ctx, tc.entryCluster, entryWithClient(ssarClient(&allowed, &probes, tc.createErr)))
			// provider.Set may have fired the OnAdd hook, which probes; reset before
			// asserting the probes an Enabled call performs.
			probes.Store(0)

			enabled, reason := gate.Enabled(ctx)
			assert.False(t, enabled)
			assert.Equal(t, tc.expectedReason, reason)
			assert.Equal(t, tc.expectedProbes, probes.Load())
		})
	}
}

func TestRBACGateEnabledWhenSSARAllows(t *testing.T) {
	ctx := context.Background()
	provider := multicluster.NewProvider()
	gate := NewRBACGate(ctx, "member", provider, testRequirement, zap.S())

	assert.False(t, isEnabled(ctx, gate))

	var allowed atomic.Bool
	var probes atomic.Int32
	allowed.Store(true)
	provider.Set(ctx, "member", entryWithClient(ssarClient(&allowed, &probes, nil)))
	// provider.Set fired the OnAdd hook, which probed once already; reset before
	// asserting the probes an Enabled call performs.
	probes.Store(0)

	enabled, reason := gate.Enabled(ctx)
	assert.True(t, enabled)
	assert.Empty(t, reason)
	assert.Equal(t, int32(len(testRequirement.Verbs)), probes.Load())
}

func TestRBACGateDisabledWhenMemberClusterEntryRemoved(t *testing.T) {
	ctx := context.Background()
	provider := multicluster.NewProvider()
	gate := NewRBACGate(ctx, "member", provider, testRequirement, zap.S())

	var allowed atomic.Bool
	var probes atomic.Int32
	allowed.Store(true)
	provider.Set(ctx, "member", entryWithClient(ssarClient(&allowed, &probes, nil)))
	assert.True(t, isEnabled(ctx, gate))

	provider.Delete(ctx, "member", "member-cluster")
	assert.False(t, isEnabled(ctx, gate))
}

func TestRBACGateProbesEveryCall(t *testing.T) {
	ctx := context.Background()
	provider := multicluster.NewProvider()
	gate := NewRBACGate(ctx, "member", provider, testRequirement, zap.S())

	var allowed atomic.Bool
	var probes atomic.Int32
	provider.Set(ctx, "member", entryWithClient(ssarClient(&allowed, &probes, nil)))

	// Every Enabled call reflects the current RBAC state and re-probes: there is no
	// caching or throttling.
	probes.Store(0)
	assert.False(t, isEnabled(ctx, gate))
	assert.Equal(t, int32(1), probes.Load())

	probes.Store(0)
	allowed.Store(true)
	assert.True(t, isEnabled(ctx, gate))
	assert.Equal(t, int32(len(testRequirement.Verbs)), probes.Load())

	probes.Store(0)
	allowed.Store(false)
	assert.False(t, isEnabled(ctx, gate))
	assert.Equal(t, int32(1), probes.Load())
}

// watchCountingController implements controller.Controller, counting Watch calls.
type watchCountingController struct {
	reconcile.Reconciler
	watches atomic.Int32
}

func (f *watchCountingController) Watch(source.TypedSource[reconcile.Request]) error {
	f.watches.Add(1)
	return nil
}

func (f *watchCountingController) Start(context.Context) error { return nil }

func (f *watchCountingController) GetLogger() logr.Logger { return logr.Discard() }

func TestRBACGateEnsureWatches(t *testing.T) {
	ctx := context.Background()
	provider := multicluster.NewProvider()
	var allowed atomic.Bool
	var probes atomic.Int32
	allowed.Store(true)
	gate := NewRBACGate(ctx, "member", provider, testRequirement, zap.S())

	ctrl := &watchCountingController{}
	gate.AddWatch(ctrl, &corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request { return nil }))

	// No member cluster entry yet: no-op.
	gate.EnsureWatches(ctx)
	assert.Zero(t, ctrl.watches.Load())

	provider.Set(ctx, "member", entryWithClient(ssarClient(&allowed, &probes, nil)))
	// The OnAdd hook probed (allowed) and attached the watch.
	assert.Equal(t, int32(1), ctrl.watches.Load())

	// Attach-once: a repeated EnsureWatches for the same entry does not re-attach.
	gate.EnsureWatches(ctx)
	assert.Equal(t, int32(1), ctrl.watches.Load())

	// A new entry (e.g. credential rotation) differs by value and re-attaches.
	provider.Set(ctx, "member", entryWithClient(ssarClient(&allowed, &probes, nil)))
	assert.Equal(t, int32(2), ctrl.watches.Load())
}

func TestRBACGateEnsureWatchesNoOpWithoutClusterNameOrProvider(t *testing.T) {
	ctx := context.Background()
	provider := multicluster.NewProvider()
	var allowed atomic.Bool
	var probes atomic.Int32
	allowed.Store(true)
	provider.Set(ctx, "member", entryWithClient(ssarClient(&allowed, &probes, nil)))

	noClusterName := NewRBACGate(ctx, "", provider, testRequirement, zap.S())
	ctrl := &watchCountingController{}
	noClusterName.AddWatch(ctrl, &corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request { return nil }))
	noClusterName.EnsureWatches(ctx)
	assert.Zero(t, ctrl.watches.Load())

	noProvider := NewRBACGate(ctx, "member", nil, testRequirement, zap.S())
	noProvider.EnsureWatches(ctx)
	assert.Zero(t, ctrl.watches.Load())
}
