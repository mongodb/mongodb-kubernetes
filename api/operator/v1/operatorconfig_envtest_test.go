package v1_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	operatorv1 "github.com/mongodb/mongodb-kubernetes/api/operator/v1"
	"github.com/mongodb/mongodb-kubernetes/test/envtest/env"
)

// TestOperatorConfigValidation proves that the OperatorConfig CRD is enforced by a
// real Kubernetes API server (booted locally via envtest).
func TestOperatorConfigValidation(t *testing.T) {
	ctx := context.Background()
	k8sClient := env.Shared(t).Client

	newOperatorConfig := func(spec operatorv1.OperatorConfigSpec) *operatorv1.OperatorConfig {
		return &operatorv1.OperatorConfig{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "test-opconfig-", Namespace: "default"},
			Spec:       spec,
		}
	}

	defaultSpec := operatorv1.OperatorConfigSpec{
		DefaultArchitecture:     operatorv1.ArchitectureNonStatic,
		MaxConcurrentReconciles: 1,
	}
	enabledSpec := defaultSpec
	enabledSpec.Search = &operatorv1.SearchConfig{Mode: operatorv1.SearchModeEnabled}
	localOnlySpec := defaultSpec
	localOnlySpec.Search = &operatorv1.SearchConfig{Mode: operatorv1.SearchModeLocalOnly}

	tests := []struct {
		name          string
		spec          operatorv1.OperatorConfigSpec
		wantSpec      operatorv1.OperatorConfigSpec
		errorContains string
	}{
		{
			name:     "empty spec is accepted without defaulting absent blocks",
			wantSpec: defaultSpec,
		},
		{
			name:     "empty search block is defaulted to Enabled",
			spec:     operatorv1.OperatorConfigSpec{Search: &operatorv1.SearchConfig{}},
			wantSpec: enabledSpec,
		},
		{
			name:     "search mode Enabled is accepted",
			spec:     operatorv1.OperatorConfigSpec{Search: &operatorv1.SearchConfig{Mode: operatorv1.SearchModeEnabled}},
			wantSpec: enabledSpec,
		},
		{
			name:     "search mode LocalOnly is accepted and preserved",
			spec:     operatorv1.OperatorConfigSpec{Search: &operatorv1.SearchConfig{Mode: operatorv1.SearchModeLocalOnly}},
			wantSpec: localOnlySpec,
		},
		{
			name:          "unsupported search mode is rejected",
			spec:          operatorv1.OperatorConfigSpec{Search: &operatorv1.SearchConfig{Mode: "Disabled"}},
			errorContains: `spec.search.mode: Unsupported value: "Disabled": supported values: "Enabled", "LocalOnly"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			operatorConfig := newOperatorConfig(tc.spec)
			err := k8sClient.Create(ctx, operatorConfig)

			if tc.errorContains == "" {
				require.NoError(t, err)
				assert.Equal(t, tc.wantSpec, operatorConfig.Spec)
				return
			}
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "expected an Invalid error, got: %v", err)
			assert.Contains(t, err.Error(), tc.errorContains)
		})
	}
}
