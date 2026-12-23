package operatorconfig

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	operatorv1 "github.com/mongodb/mongodb-kubernetes/api/operator/v1"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

const testNamespace = "test-ns"

func testScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = operatorv1.AddToScheme(s)
	return s
}

func TestLoad_AbsentCR(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme()).Build()

	cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

	require.NoError(t, err)
	assert.Empty(t, cfg.ResourceVersion)
	assert.Equal(t, operatorv1.ArchitectureNonStatic, cfg.Spec.DefaultArchitecture)
	assert.Equal(t, 1, cfg.Spec.MaxConcurrentReconciles)
	// MultiCluster is a pointer; withDefaults must materialise it and default the timeout
	require.NotNil(t, cfg.Spec.MultiCluster)
	assert.Equal(t, 10, cfg.Spec.MultiCluster.MemberClusterClientTimeout)
	assert.Equal(t, 5, cfg.Spec.MultiCluster.MemberClusterRequiredHealthyStreak)
	// AutomaticRecovery is a pointer; withDefaults must materialise it and default mode+delay
	require.NotNil(t, cfg.Spec.AutomaticRecovery)
	assert.Equal(t, operatorv1.FeatureModeEnabled, cfg.Spec.AutomaticRecovery.Mode)
	assert.Equal(t, 1200, cfg.Spec.AutomaticRecovery.Delay)
	// Proxy is a pointer; withDefaults must materialise it and default the policy
	require.NotNil(t, cfg.Spec.Proxy)
	assert.Equal(t, operatorv1.ProxyEnvPropagationPolicyNoPropagation, cfg.Spec.Proxy.EnvPropagationPolicy)
	// Search is a pointer; withDefaults must materialise it and default the mode, so an operator
	// without an OperatorConfig never reconciles MongoDBSearch as one operator per cluster
	require.NotNil(t, cfg.Spec.Search)
	assert.Equal(t, operatorv1.SearchModeEnabled, cfg.Spec.Search.Mode)
}

func TestLoad_Search(t *testing.T) {
	for _, tc := range []struct {
		name   string
		search *operatorv1.SearchConfig
		want   operatorv1.SearchMode
	}{
		{
			name: "omitted search block defaults to Enabled",
			want: operatorv1.SearchModeEnabled,
		},
		{
			name:   "empty search block defaults to Enabled",
			search: &operatorv1.SearchConfig{},
			want:   operatorv1.SearchModeEnabled,
		},
		{
			name:   "explicit Enabled is preserved",
			search: &operatorv1.SearchConfig{Mode: operatorv1.SearchModeEnabled},
			want:   operatorv1.SearchModeEnabled,
		},
		{
			name:   "explicit LocalOnly is preserved",
			search: &operatorv1.SearchConfig{Mode: operatorv1.SearchModeLocalOnly},
			want:   operatorv1.SearchModeLocalOnly,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := &operatorv1.OperatorConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      util.DefaultOperatorConfigName,
					Namespace: testNamespace,
				},
				Spec: operatorv1.OperatorConfigSpec{Search: tc.search},
			}
			c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

			cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

			require.NoError(t, err)
			require.NotNil(t, cfg.Spec.Search)
			assert.Equal(t, tc.want, cfg.Spec.Search.Mode)
		})
	}
}

func TestLoad_Proxy(t *testing.T) {
	t.Run("omitted proxy block defaults to NoPropagation", func(t *testing.T) {
		cr := &operatorv1.OperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      util.DefaultOperatorConfigName,
				Namespace: testNamespace,
			},
		}
		c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

		cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

		require.NoError(t, err)
		require.NotNil(t, cfg.Spec.Proxy)
		assert.Equal(t, operatorv1.ProxyEnvPropagationPolicyNoPropagation, cfg.Spec.Proxy.EnvPropagationPolicy)
	})

	t.Run("explicit Propagate is preserved", func(t *testing.T) {
		cr := &operatorv1.OperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      util.DefaultOperatorConfigName,
				Namespace: testNamespace,
			},
			Spec: operatorv1.OperatorConfigSpec{
				Proxy: &operatorv1.ProxyConfig{
					EnvPropagationPolicy: operatorv1.ProxyEnvPropagationPolicyPropagate,
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

		cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

		require.NoError(t, err)
		require.NotNil(t, cfg.Spec.Proxy)
		assert.Equal(t, operatorv1.ProxyEnvPropagationPolicyPropagate, cfg.Spec.Proxy.EnvPropagationPolicy)
	})
}

func TestLoad_AutomaticRecovery(t *testing.T) {
	t.Run("omitted automaticRecovery block defaults to Enabled/1200", func(t *testing.T) {
		cr := &operatorv1.OperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      util.DefaultOperatorConfigName,
				Namespace: testNamespace,
			},
		}
		c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

		cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

		require.NoError(t, err)
		require.NotNil(t, cfg.Spec.AutomaticRecovery)
		assert.Equal(t, operatorv1.FeatureModeEnabled, cfg.Spec.AutomaticRecovery.Mode)
		assert.Equal(t, 1200, cfg.Spec.AutomaticRecovery.Delay)
	})

	t.Run("explicit Disabled mode is preserved", func(t *testing.T) {
		cr := &operatorv1.OperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      util.DefaultOperatorConfigName,
				Namespace: testNamespace,
			},
			Spec: operatorv1.OperatorConfigSpec{
				AutomaticRecovery: &operatorv1.AutomaticRecoveryConfig{
					Mode:  operatorv1.FeatureModeDisabled,
					Delay: 600,
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

		cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

		require.NoError(t, err)
		require.NotNil(t, cfg.Spec.AutomaticRecovery)
		assert.Equal(t, operatorv1.FeatureModeDisabled, cfg.Spec.AutomaticRecovery.Mode)
		assert.Equal(t, 600, cfg.Spec.AutomaticRecovery.Delay)
	})

	t.Run("present block with omitted delay defaults to 1200", func(t *testing.T) {
		// delay's minimum is 1, so a zero value only occurs when the field is omitted and is
		// sentinel-defaulted to 1200.
		cr := &operatorv1.OperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      util.DefaultOperatorConfigName,
				Namespace: testNamespace,
			},
			Spec: operatorv1.OperatorConfigSpec{
				AutomaticRecovery: &operatorv1.AutomaticRecoveryConfig{
					Mode: operatorv1.FeatureModeDisabled,
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

		cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

		require.NoError(t, err)
		require.NotNil(t, cfg.Spec.AutomaticRecovery)
		assert.Equal(t, operatorv1.FeatureModeDisabled, cfg.Spec.AutomaticRecovery.Mode)
		assert.Equal(t, 1200, cfg.Spec.AutomaticRecovery.Delay)
	})
}

func TestLoad_MemberClusterClientTimeout(t *testing.T) {
	t.Run("omitted multiCluster block defaults to 10", func(t *testing.T) {
		cr := &operatorv1.OperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      util.DefaultOperatorConfigName,
				Namespace: testNamespace,
			},
		}
		c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

		cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

		require.NoError(t, err)
		require.NotNil(t, cfg.Spec.MultiCluster)
		assert.Equal(t, 10, cfg.Spec.MultiCluster.MemberClusterClientTimeout)
	})

	t.Run("explicit value is preserved", func(t *testing.T) {
		cr := &operatorv1.OperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      util.DefaultOperatorConfigName,
				Namespace: testNamespace,
			},
			Spec: operatorv1.OperatorConfigSpec{
				MultiCluster: &operatorv1.MultiClusterConfig{
					MemberClusterClientTimeout: 42,
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

		cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

		require.NoError(t, err)
		require.NotNil(t, cfg.Spec.MultiCluster)
		assert.Equal(t, 42, cfg.Spec.MultiCluster.MemberClusterClientTimeout)
	})
}

func TestLoad_MemberClusterRequiredHealthyStreak(t *testing.T) {
	t.Run("omitted multiCluster block defaults to 5", func(t *testing.T) {
		cr := &operatorv1.OperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      util.DefaultOperatorConfigName,
				Namespace: testNamespace,
			},
		}
		c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

		cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

		require.NoError(t, err)
		require.NotNil(t, cfg.Spec.MultiCluster)
		assert.Equal(t, 5, cfg.Spec.MultiCluster.MemberClusterRequiredHealthyStreak)
	})

	t.Run("explicit value is preserved", func(t *testing.T) {
		cr := &operatorv1.OperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      util.DefaultOperatorConfigName,
				Namespace: testNamespace,
			},
			Spec: operatorv1.OperatorConfigSpec{
				MultiCluster: &operatorv1.MultiClusterConfig{
					MemberClusterRequiredHealthyStreak: 7,
				},
			},
		}
		c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

		cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

		require.NoError(t, err)
		require.NotNil(t, cfg.Spec.MultiCluster)
		assert.Equal(t, 7, cfg.Spec.MultiCluster.MemberClusterRequiredHealthyStreak)
	})
}

func TestLoad_PresentCR(t *testing.T) {
	cr := &operatorv1.OperatorConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      util.DefaultOperatorConfigName,
			Namespace: testNamespace,
		},
		Spec: operatorv1.OperatorConfigSpec{
			MaxConcurrentReconciles: 4,
		},
	}
	c := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(cr).Build()

	cfg, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

	require.NoError(t, err)
	assert.Equal(t, 4, cfg.Spec.MaxConcurrentReconciles)
	// DefaultArchitecture was omitted in the CR; withDefaults fills it in
	assert.Equal(t, operatorv1.ArchitectureNonStatic, cfg.Spec.DefaultArchitecture)
	assert.NotEmpty(t, cfg.ResourceVersion)
}

func TestLoad_ClientError(t *testing.T) {
	c := &failingClient{fake.NewClientBuilder().WithScheme(testScheme()).Build()}

	_, err := Load(context.Background(), c, testNamespace, util.DefaultOperatorConfigName)

	require.Error(t, err)
}

// failingClient wraps a fake client and forces Get to return a non-NotFound error.
type failingClient struct {
	client.Client
}

func (f *failingClient) Get(_ context.Context, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return fmt.Errorf("simulated API server failure")
}
