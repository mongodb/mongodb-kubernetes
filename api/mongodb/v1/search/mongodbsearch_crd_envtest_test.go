package search_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	userv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/user"
	"github.com/mongodb/mongodb-kubernetes/test/envtest/env"
)

// TestMain boots one envtest control plane shared by all tests in this package
// (see test/envtest/env). Future envtest-based tests in this package should use
// env.Shared(t) instead of starting their own environment.
func TestMain(m *testing.M) {
	os.Exit(env.RunShared(m, env.WithCRDs("mongodb.com_mongodbsearch.yaml")))
}

func TestMongoDBSearchServiceMetadataPersistence(t *testing.T) {
	k8sClient := env.Shared(t).Client
	search := &searchv1.MongoDBSearch{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "service-metadata-", Namespace: "default"},
		Spec: searchv1.MongoDBSearchSpec{
			Source: &searchv1.MongoDBSource{ExternalMongoDBSource: &searchv1.ExternalMongoDBSource{
				ShardedCluster: &searchv1.ExternalShardedClusterConfig{
					Router: searchv1.ExternalRouterConfig{Hosts: []string{"mongos.example:27017"}},
					Shards: []searchv1.ExternalShardConfig{{ShardName: "shard-0", Hosts: []string{"shard.example:27017"}}},
				},
			}},
			Clusters: []searchv1.ClusterSpec{{
				Service: &v1.ServiceConfiguration{MetadataWrapper: v1.ServiceMetadataWrapper{
					Labels:      map[string]string{"app.kubernetes.io/component": "search"},
					Annotations: map[string]string{"example.com/note": "cluster"},
				}},
				ShardOverrides: []searchv1.ShardOverride{{
					ShardNames: []string{"shard-0"},
					Service: &v1.ServiceConfiguration{MetadataWrapper: v1.ServiceMetadataWrapper{
						Labels:      map[string]string{"example.com/team": "shard"},
						Annotations: map[string]string{"example.com/note": "shard"},
					}},
				}},
			}},
		},
	}
	want := search.DeepCopy()
	require.NoError(t, k8sClient.Create(t.Context(), search))
	t.Cleanup(func() { require.NoError(t, k8sClient.Delete(context.Background(), search)) })
	var fetched searchv1.MongoDBSearch
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(search), &fetched))
	require.Len(t, fetched.Spec.Clusters, 1)
	require.Len(t, fetched.Spec.Clusters[0].ShardOverrides, 1)
	assert.Equal(t, want.Spec.Clusters[0].Service, fetched.Spec.Clusters[0].Service)
	assert.Equal(t, want.Spec.Clusters[0].ShardOverrides[0].Service, fetched.Spec.Clusters[0].ShardOverrides[0].Service)
}

// TestMongoDBSearchCELValidation proves that the CEL validation rules defined on
// the MongoDBSearch CRD are enforced by a real Kubernetes API server (booted
// locally via envtest). It covers both create-time rules and the oldSelf-based
// transition rule, neither of which can be exercised by plain Go unit tests.
func TestMongoDBSearchCELValidation(t *testing.T) {
	ctx := context.Background()
	k8sClient := env.Shared(t).Client

	newSearch := func(clusters ...searchv1.ClusterSpec) *searchv1.MongoDBSearch {
		return &searchv1.MongoDBSearch{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cel-", Namespace: "default"},
			Spec:       searchv1.MongoDBSearchSpec{Clusters: clusters},
		}
	}

	tests := []struct {
		name string
		// create is the spec.clusters value submitted on create.
		create []searchv1.ClusterSpec
		// update, when non-nil, replaces spec.clusters in an update after a
		// successful create; the expectation then applies to that update
		// (for oldSelf-based transition rules).
		update []searchv1.ClusterSpec
		// errorContains is the expected CEL validation message;
		// empty means the operation must succeed.
		errorContains string
	}{
		{
			name:   "valid minimal spec is accepted",
			create: []searchv1.ClusterSpec{{}},
		},
		{
			name: "loadBalancer must set exactly one of managed or unmanaged",
			create: []searchv1.ClusterSpec{{
				LoadBalancer: &searchv1.LoadBalancerConfig{
					Managed:   &searchv1.ManagedLBConfig{},
					Unmanaged: &searchv1.UnmanagedLBConfig{},
				},
			}},
			errorContains: "exactly one of managed or unmanaged must be set",
		},
		{
			name: "circuit breaker accepts a fixed retry limit (budgetPercent 0)",
			create: []searchv1.ClusterSpec{{LoadBalancer: managedLBWithCircuitBreaker(searchv1.EnvoyCircuitBreaker{
				MaxConnections: new(uint32(1)), MaxPendingRequests: new(uint32(1)), MaxRequests: new(uint32(1)),
				RetryBudget: &searchv1.EnvoyRetryBudget{BudgetPercent: new(uint32(0)), MinRetryConcurrency: new(uint32(1))},
			})}},
		},
		{
			name: "circuit breaker accepts retry budget percent 100",
			create: []searchv1.ClusterSpec{{LoadBalancer: managedLBWithCircuitBreaker(searchv1.EnvoyCircuitBreaker{
				RetryBudget: &searchv1.EnvoyRetryBudget{BudgetPercent: new(uint32(100))},
			})}},
		},
		{
			name: "circuit breaker max connections is at least 1",
			create: []searchv1.ClusterSpec{{LoadBalancer: managedLBWithCircuitBreaker(searchv1.EnvoyCircuitBreaker{
				MaxConnections: new(uint32(0)),
			})}},
			errorContains: "should be greater than or equal to 1",
		},
		{
			name: "circuit breaker max pending requests is at least 1",
			create: []searchv1.ClusterSpec{{LoadBalancer: managedLBWithCircuitBreaker(searchv1.EnvoyCircuitBreaker{
				MaxPendingRequests: new(uint32(0)),
			})}},
			errorContains: "should be greater than or equal to 1",
		},
		{
			name: "circuit breaker max requests is at least 1",
			create: []searchv1.ClusterSpec{{LoadBalancer: managedLBWithCircuitBreaker(searchv1.EnvoyCircuitBreaker{
				MaxRequests: new(uint32(0)),
			})}},
			errorContains: "should be greater than or equal to 1",
		},
		{
			name: "circuit breaker retry budget percent is at most 100",
			create: []searchv1.ClusterSpec{{LoadBalancer: managedLBWithCircuitBreaker(searchv1.EnvoyCircuitBreaker{
				RetryBudget: &searchv1.EnvoyRetryBudget{BudgetPercent: new(uint32(101))},
			})}},
			errorContains: "should be less than or equal to 100",
		},
		{
			name: "circuit breaker min retry concurrency is at least 1",
			create: []searchv1.ClusterSpec{{LoadBalancer: managedLBWithCircuitBreaker(searchv1.EnvoyCircuitBreaker{
				RetryBudget: &searchv1.EnvoyRetryBudget{MinRetryConcurrency: new(uint32(0))},
			})}},
			errorContains: "should be greater than or equal to 1",
		},
		{
			name: "cluster names are required when more than one cluster is specified",
			create: []searchv1.ClusterSpec{
				{Index: new(int32(0))},
				{Index: new(int32(1))},
			},
			errorContains: "clusters[].name must be set and unique when more than one cluster is specified",
		},
		{
			name: "cluster index must be unique",
			create: []searchv1.ClusterSpec{
				{Name: "cluster-a", Index: new(int32(0))},
				{Name: "cluster-b", Index: new(int32(0))},
			},
			errorContains: "clusters[].index must be unique when set",
		},
		{
			name:          "cluster name is immutable for an existing index",
			create:        []searchv1.ClusterSpec{{Name: "cluster-a", Index: new(int32(0))}},
			update:        []searchv1.ClusterSpec{{Name: "cluster-b", Index: new(int32(0))}},
			errorContains: "clusters[].name is immutable for an existing cluster index",
		},
		{
			name: "service labels accept non-operator keys",
			create: []searchv1.ClusterSpec{{Service: &v1.ServiceConfiguration{MetadataWrapper: v1.ServiceMetadataWrapper{
				Labels: map[string]string{"app.kubernetes.io/component": "search"},
			}}}},
		},
		{
			name: "service labels reject operator-managed keys",
			create: []searchv1.ClusterSpec{{Service: &v1.ServiceConfiguration{MetadataWrapper: v1.ServiceMetadataWrapper{
				Labels: map[string]string{"component": "user"},
			}}}},
			errorContains: "must not set operator-managed label keys",
		},
		{
			name:   "managed LB numRetries accepts the largest value mongot can parse as numRetries+1",
			create: []searchv1.ClusterSpec{{LoadBalancer: managedLBWithNumRetries(2147483646)}},
		},
		{
			name:          "managed LB numRetries rejects values whose max-attempt header overflows int32",
			create:        []searchv1.ClusterSpec{{LoadBalancer: managedLBWithNumRetries(2147483647)}},
			errorContains: "should be less than or equal to 2147483646",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			search := newSearch(tc.create...)
			err := k8sClient.Create(ctx, search)

			if tc.update != nil {
				require.NoError(t, err)
				search.Spec.Clusters = tc.update
				err = k8sClient.Update(ctx, search)
			}

			if tc.errorContains == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "expected an Invalid error, got: %v", err)
			assert.Contains(t, err.Error(), tc.errorContains)
		})
	}
}

func managedLBWithCircuitBreaker(cb searchv1.EnvoyCircuitBreaker) *searchv1.LoadBalancerConfig {
	return &searchv1.LoadBalancerConfig{Managed: &searchv1.ManagedLBConfig{CircuitBreaker: &cb}}
}

// TestMongoDBSearchCircuitBreakerBoundsOutsideUint32 submits unstructured objects: the Go uint32 fields
// cannot hold values outside their range, and Kubernetes does not enforce the schema's int32 format.
func TestMongoDBSearchCircuitBreakerBoundsOutsideUint32(t *testing.T) {
	ctx := context.Background()
	k8sClient := env.Shared(t).Client

	newSearch := func(circuitBreaker map[string]any) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "mongodb.com/v1",
			"kind":       "MongoDBSearch",
			"spec": map[string]any{"clusters": []any{map[string]any{
				"loadBalancer": map[string]any{"managed": map[string]any{"circuitBreaker": circuitBreaker}},
			}}},
		}}
		obj.SetGenerateName("test-cb-bounds-")
		obj.SetNamespace("default")
		return obj
	}

	const aboveMax = "should be less than or equal to 2147483647"
	tests := map[string]struct {
		circuitBreaker map[string]any
		errorContains  string
	}{
		"maxConnections above max":      {map[string]any{"maxConnections": int64(2147483648)}, aboveMax},
		"maxPendingRequests above max":  {map[string]any{"maxPendingRequests": int64(2147483648)}, aboveMax},
		"maxRequests above max":         {map[string]any{"maxRequests": int64(2147483648)}, aboveMax},
		"minRetryConcurrency above max": {map[string]any{"retryBudget": map[string]any{"minRetryConcurrency": int64(2147483648)}}, aboveMax},
		"budgetPercent negative":        {map[string]any{"retryBudget": map[string]any{"budgetPercent": int64(-1)}}, "should be greater than or equal to 0"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := k8sClient.Create(ctx, newSearch(tc.circuitBreaker))
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "expected an Invalid error, got: %v", err)
			assert.Contains(t, err.Error(), tc.errorContains)
		})
	}

	require.NoError(t, k8sClient.Create(ctx, newSearch(map[string]any{
		"maxConnections": int64(2147483647), "maxPendingRequests": int64(2147483647), "maxRequests": int64(2147483647),
		"retryBudget": map[string]any{"minRetryConcurrency": int64(2147483647)},
	})), "the maximum must be accepted")
}

// TestMongoDBSearchCELValidationSourceOIDC proves the spec.source.oidc CEL rules on a
// real Kubernetes API server (envtest), like TestMongoDBSearchCELValidation.
func TestMongoDBSearchCELValidationSourceOIDC(t *testing.T) {
	ctx := context.Background()
	k8sClient := env.Shared(t).Client

	newOIDCSearch := func(source *searchv1.MongoDBSource) *searchv1.MongoDBSearch {
		return &searchv1.MongoDBSearch{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "test-cel-oidc-", Namespace: "default"},
			Spec:       searchv1.MongoDBSearchSpec{Clusters: []searchv1.ClusterSpec{{}}, Source: source},
		}
	}

	validOIDC := func() *searchv1.OIDCAuth {
		return &searchv1.OIDCAuth{
			TokenEndpoint:     "https://idp.example.com/realms/search/protocol/openid-connect/token",
			ClientID:          "search-sync-source",
			ClientSecretRef:   userv1.SecretKeyRef{Name: "my-oidc-client-secret", Key: "clientSecret"},
			IdPCAConfigMapRef: corev1.LocalObjectReference{Name: "my-idp-ca"},
		}
	}

	// One row per rule the CRD CEL markers enforce, with mutate fields instead of per-case
	// closures. TestValidateOIDCAuthConfig pins the Go backstop branches for the same rules.
	tests := []struct {
		name          string
		mutateOIDC    func(*searchv1.OIDCAuth)
		mutateSource  func(*searchv1.MongoDBSource)
		errorContains string
	}{
		{name: "valid spec.source.oidc is accepted"},
		{
			name:          "tokenEndpoint with a non-https scheme is rejected",
			mutateOIDC:    func(o *searchv1.OIDCAuth) { o.TokenEndpoint = "http://idp.example.com/token" },
			errorContains: "tokenEndpoint must be an absolute HTTPS URI with a host and no userinfo or fragment",
		},
		{
			name:          "tokenEndpoint with an empty host is rejected",
			mutateOIDC:    func(o *searchv1.OIDCAuth) { o.TokenEndpoint = "https:///token" },
			errorContains: "tokenEndpoint must be an absolute HTTPS URI with a host and no userinfo or fragment",
		},
		{
			name:          "tokenEndpoint with a port-only authority is rejected",
			mutateOIDC:    func(o *searchv1.OIDCAuth) { o.TokenEndpoint = "https://:443/token" },
			errorContains: "tokenEndpoint must be an absolute HTTPS URI with a host and no userinfo or fragment",
		},
		{
			name:          "tokenEndpoint with a non-numeric port is rejected",
			mutateOIDC:    func(o *searchv1.OIDCAuth) { o.TokenEndpoint = "https://idp.example.com:port/token" },
			errorContains: "tokenEndpoint must be an absolute HTTPS URI with a host and no userinfo or fragment",
		},
		{
			name:       "tokenEndpoint with @ in the path is accepted",
			mutateOIDC: func(o *searchv1.OIDCAuth) { o.TokenEndpoint = "https://idp.example.com/oauth2/v2/token@alias" },
		},
		{
			name:       "tokenEndpoint with a port and query is accepted",
			mutateOIDC: func(o *searchv1.OIDCAuth) { o.TokenEndpoint = "https://idp.example.com:8443/oauth2/token?x=1" },
		},
		{
			// The scheme is matched case-insensitively, matching url.Parse on the Go side.
			name:       "tokenEndpoint with an uppercase https scheme is accepted",
			mutateOIDC: func(o *searchv1.OIDCAuth) { o.TokenEndpoint = "HTTPS://idp.example.com/token" },
		},
		{
			name: "oidc and x509 are mutually exclusive",
			mutateSource: func(src *searchv1.MongoDBSource) {
				src.X509 = &searchv1.X509Auth{ClientCertificateSecret: corev1.LocalObjectReference{Name: "my-cert"}}
			},
			errorContains: "spec.source.oidc is mutually exclusive with spec.source.x509, spec.source.passwordSecretRef, and spec.source.username",
		},
		{
			name: "oidc and passwordSecretRef are mutually exclusive",
			mutateSource: func(src *searchv1.MongoDBSource) {
				src.PasswordSecretRef = &userv1.SecretKeyRef{Name: "my-password"}
			},
			errorContains: "spec.source.oidc is mutually exclusive with spec.source.x509, spec.source.passwordSecretRef, and spec.source.username",
		},
		{
			name: "oidc and username are mutually exclusive",
			mutateSource: func(src *searchv1.MongoDBSource) {
				src.Username = new("some-user")
			},
			errorContains: "spec.source.oidc is mutually exclusive with spec.source.x509, spec.source.passwordSecretRef, and spec.source.username",
		},
		{
			name:          "clientSecretSecretRef without key is rejected",
			mutateOIDC:    func(o *searchv1.OIDCAuth) { o.ClientSecretRef = userv1.SecretKeyRef{Name: "my-oidc-client-secret"} },
			errorContains: "clientSecretSecretRef.name, clientSecretSecretRef.key, and idpCAConfigMapRef.name must not be empty",
		},
		{
			name:          "idpCAConfigMapRef with an empty name is rejected",
			mutateOIDC:    func(o *searchv1.OIDCAuth) { o.IdPCAConfigMapRef = corev1.LocalObjectReference{} },
			errorContains: "clientSecretSecretRef.name, clientSecretSecretRef.key, and idpCAConfigMapRef.name must not be empty",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oidc := validOIDC()
			if tc.mutateOIDC != nil {
				tc.mutateOIDC(oidc)
			}
			source := &searchv1.MongoDBSource{OIDC: oidc}
			if tc.mutateSource != nil {
				tc.mutateSource(source)
			}

			search := newOIDCSearch(source)
			err := k8sClient.Create(ctx, search)

			if tc.errorContains == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.True(t, apierrors.IsInvalid(err), "expected an Invalid error, got: %v", err)
			assert.Contains(t, err.Error(), tc.errorContains)
		})
	}
}

func managedLBWithNumRetries(n uint32) *searchv1.LoadBalancerConfig {
	return &searchv1.LoadBalancerConfig{Managed: &searchv1.ManagedLBConfig{RetryPolicy: &searchv1.EnvoyRetryPolicy{NumRetries: &n}}}
}
