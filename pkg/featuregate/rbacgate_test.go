package featuregate

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	authorizationv1 "k8s.io/api/authorization/v1"

	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

var testRequirement = RBACRequirement{Group: "mongodb.com", Resource: "clustermongodbroles", Verbs: []string{"get", "list", "watch"}}

// ssarClient returns a fake client whose SelfSubjectAccessReview creates are answered
// according to the allowed flag, or fail with createErr when it is non-nil; probes counts
// the SSAR requests seen.
func ssarClient(allowed *atomic.Bool, probes *atomic.Int32, createErr error) client.Client {
	scheme := runtime.NewScheme()
	if err := authorizationv1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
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
			gate := NewRBACGate(tc.gateCluster, provider, testRequirement)

			var allowed atomic.Bool
			var probes atomic.Int32
			provider.Set(ctx, tc.entryCluster, entryWithClient(ssarClient(&allowed, &probes, tc.createErr)))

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
	gate := NewRBACGate("member", provider, testRequirement)

	assert.False(t, isEnabled(ctx, gate))

	var allowed atomic.Bool
	var probes atomic.Int32
	allowed.Store(true)
	provider.Set(ctx, "member", entryWithClient(ssarClient(&allowed, &probes, nil)))

	enabled, reason := gate.Enabled(ctx)
	assert.True(t, enabled)
	assert.Empty(t, reason)
	assert.Equal(t, int32(len(testRequirement.Verbs)), probes.Load())
}

func TestRBACGateDisabledWhenMemberClusterEntryRemoved(t *testing.T) {
	ctx := context.Background()
	provider := multicluster.NewProvider()
	gate := NewRBACGate("member", provider, testRequirement)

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
	gate := NewRBACGate("member", provider, testRequirement)

	var allowed atomic.Bool
	var probes atomic.Int32
	provider.Set(ctx, "member", entryWithClient(ssarClient(&allowed, &probes, nil)))

	// Every Enabled call reflects the current RBAC state and re-probes: there is no
	// caching or throttling.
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
