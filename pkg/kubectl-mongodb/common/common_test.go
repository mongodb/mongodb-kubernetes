package common

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ghodss/yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"

	cryptorand "crypto/rand"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const testKubeconfig = `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: ZHNqaA==
    server: https://api.member-cluster-0
  name: member-cluster-0
- cluster:
    certificate-authority-data: ZHNqaA==
    server: https://api.member-cluster-1
  name: member-cluster-1
- cluster:
    certificate-authority-data: ZHNqaA==
    server: https://api.member-cluster-2
  name: member-cluster-2
contexts:
- context:
    cluster: member-cluster-0
    namespace: citi
    user: member-cluster-0
  name: member-cluster-0
- context:
    cluster: member-cluster-1
    namespace: citi
    user: member-cluster-1
  name: member-cluster-1
- context:
    cluster: member-cluster-2
    namespace: citi
    user: member-cluster-2
  name: member-cluster-2
current-context: member-cluster-0
kind: Config
preferences: {}
users:
- name: member-cluster-0
  user:
    client-certificate-data: ZHNqaA==
    client-key-data: ZHNqaA==
`

func init() {
	// we lower this to not make unit tests fast
	PollingInterval = time.Millisecond
	PollingTimeout = time.Second * 1
}

func testFlags(t *testing.T, cleanup bool) Flags {
	memberClusters := []string{"member-cluster-0", "member-cluster-1", "member-cluster-2"}
	kubeconfig, err := clientcmd.Load([]byte(testKubeconfig))
	assert.NoError(t, err)

	memberClusterApiServerUrls, err := GetMemberClusterApiServerUrls(kubeconfig, memberClusters)
	assert.NoError(t, err)

	return Flags{
		MemberClusterApiServerUrls:    memberClusterApiServerUrls,
		MemberClusters:                memberClusters,
		ServiceAccount:                "mongodb-kubernetes-operator-multicluster",
		CentralCluster:                "central-cluster",
		MemberClusterNamespace:        "member-namespace",
		CentralClusterNamespace:       "central-namespace",
		Cleanup:                       cleanup,
		ClusterScoped:                 false,
		CreateTelemetryClusterRoles:   true,
		CreateMongoDBRolesClusterRole: true,
		OperatorName:                  DefaultOperatorName,
		CreateServiceAccountSecrets:   true,
	}
}

func TestNamespaces_GetsCreated_WhenTheyDoNotExit(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	assert.NoError(t, err)

	assertMemberClusterNamespacesExist(t, ctx, clientMap, flags)
	assertCentralClusterNamespacesExist(t, ctx, clientMap, flags)
}

func TestExistingNamespaces_DoNotCause_AlreadyExistsErrors(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags, namespaceResourceType)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	assert.NoError(t, err)

	assertMemberClusterNamespacesExist(t, ctx, clientMap, flags)
	assertCentralClusterNamespacesExist(t, ctx, clientMap, flags)
}

func TestServiceAccount_GetsCreate_WhenTheyDoNotExit(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	require.NoError(t, err)
	assertServiceAccountsExist(t, ctx, clientMap, flags)
}

func TestExistingServiceAccounts_DoNotCause_AlreadyExistsErrors(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags, serviceAccountResourceType)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	require.NoError(t, err)
	assertServiceAccountsExist(t, ctx, clientMap, flags)
}

func TestDatabaseRoles_GetCreated(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	flags.ClusterScoped = true
	flags.InstallDatabaseRoles = true

	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	require.NoError(t, err)
	assertDatabaseRolesExist(t, ctx, clientMap, flags)
}

func TestCopyDatabaseRoles(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	ns := flags.MemberClusterNamespace

	t.Run("copies the metrics forwarder resources from the source cluster", func(t *testing.T) {
		src := NewKubeClientContainer(nil, newFakeClientset(ctx, "src", nil), nil)
		dst := NewKubeClientContainer(nil, newFakeClientset(ctx, "dst", nil), nil)
		require.NoError(t, createDatabaseRoles(ctx, src, flags))

		require.NoError(t, copyDatabaseRoles(ctx, src, dst, ns))

		_, err := dst.CoreV1().ServiceAccounts(ns).Get(ctx, MetricsForwarderName, metav1.GetOptions{})
		require.NoError(t, err)
		r, err := dst.RbacV1().Roles(ns).Get(ctx, MetricsForwarderName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, metricsForwarderRoleRules(), r.Rules)
		_, err = dst.RbacV1().RoleBindings(ns).Get(ctx, MetricsForwarderName, metav1.GetOptions{})
		require.NoError(t, err)
	})

	t.Run("fails when the source cluster lacks the metrics forwarder service account", func(t *testing.T) {
		src := NewKubeClientContainer(nil, newFakeClientset(ctx, "src", nil), nil)
		dst := NewKubeClientContainer(nil, newFakeClientset(ctx, "dst", nil), nil)
		require.NoError(t, createDatabaseRoles(ctx, src, flags))
		require.NoError(t, src.CoreV1().ServiceAccounts(ns).Delete(ctx, MetricsForwarderName, metav1.DeleteOptions{}))

		err := copyDatabaseRoles(ctx, src, dst, ns)

		require.Error(t, err)
		assert.Contains(t, err.Error(), MetricsForwarderName)
	})
}

func TestRoles_GetsCreated_WhenTheyDoesNotExit(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	require.NoError(t, err)
	assertMemberRolesExist(t, ctx, clientMap, flags)
}

func TestExistingRoles_DoNotCause_AlreadyExistsErrors(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags, roleResourceType)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	require.NoError(t, err)
	assertMemberRolesExist(t, ctx, clientMap, flags)
}

func TestClusterRoles_DoNotGetCreated_WhenNotSpecified(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	flags.ClusterScoped = false

	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	require.NoError(t, err)
	assertMemberRolesExist(t, ctx, clientMap, flags)
	assertCentralRolesExist(t, ctx, clientMap, flags)
}

func Test_TelemetryClusterRoles_GetCreated_WhenNotSpecified(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)

	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	require.NoError(t, err)
	assertClusterRoles(t, ctx, clientMap, flags, false, true, clusterTypeCentral)
}

func TestClusterRoles_GetCreated_WhenSpecified(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	flags.ClusterScoped = true

	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	require.NoError(t, err)
	assertMemberRolesDoNotExist(t, ctx, clientMap, flags)
	assertMemberClusterRolesExist(t, ctx, clientMap, flags)
}

func TestCentralCluster_GetsRegularRoleCreated_WhenClusterScoped_IsSpecified(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	flags.ClusterScoped = true

	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	assert.NoError(t, err)
}

func TestCentralCluster_GetsRegularRoleCreated_WhenNonClusterScoped_IsSpecified(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	flags.ClusterScoped = false

	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)

	require.NoError(t, err)
	assertCentralRolesExist(t, ctx, clientMap, flags)
}

func TestClusterRole_GetsCertManagerRules_WhenGrantedLater(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	flags.ClusterScoped = true
	flags.CreateManagedCertificateRoles = false

	clientMap := getClientResources(ctx, flags)
	require.NoError(t, EnsureMultiClusterResources(ctx, flags, clientMap))

	centralRole := getClusterRole(t, ctx, clientMap, flags, buildCentralEntityClusterRole(false).Name)
	assert.False(t, containsCertManagerRules(centralRole), "no cert-manager rules are granted in the first run")

	// The same cluster, this time with the cert-manager roles asked for.
	// make sure that the roles now has cert-manager related rules
	flags.CreateManagedCertificateRoles = true
	require.NoError(t, EnsureMultiClusterResources(ctx, flags, clientMap))

	centralRole = getClusterRole(t, ctx, clientMap, flags, buildCentralEntityClusterRole(true).Name)
	assert.True(t, containsCertManagerRules(centralRole), "the second run has to add the cert-manager rules to the existing cluster role")
}

func TestCentralRoles_GrantVoyageRouterAccess(t *testing.T) {
	for _, clusterScoped := range []bool{true, false} {
		t.Run(fmt.Sprintf("clusterScoped=%t", clusterScoped), func(t *testing.T) {
			ctx := context.Background()
			flags := testFlags(t, false)
			flags.ClusterScoped = clusterScoped

			clientMap := getClientResources(ctx, flags)
			require.NoError(t, EnsureMultiClusterResources(ctx, flags, clientMap))

			var centralRules []rbacv1.PolicyRule
			if clusterScoped {
				centralRules = getClusterRole(t, ctx, clientMap, flags, buildCentralEntityClusterRole(false).Name).Rules
			} else {
				role, err := clientMap[flags.CentralCluster].RbacV1().Roles(flags.CentralClusterNamespace).Get(ctx, buildCentralEntityRole(flags.CentralClusterNamespace, false).Name, metav1.GetOptions{})
				require.NoError(t, err)
				centralRules = role.Rules
			}

			for _, resource := range []string{"voyagerouters", "voyagerouters/finalizers", "voyagerouters/status"} {
				assert.True(t, grantsResource(centralRules, "ai.mongodb.com", resource), "the central role must grant %s", resource)
			}

			var memberRules []rbacv1.PolicyRule
			if clusterScoped {
				role, err := clientMap[flags.MemberClusters[0]].RbacV1().ClusterRoles().Get(ctx, buildMemberEntityClusterRole().Name, metav1.GetOptions{})
				require.NoError(t, err)
				memberRules = role.Rules
			} else {
				role, err := clientMap[flags.MemberClusters[0]].RbacV1().Roles(flags.MemberClusterNamespace).Get(ctx, buildMemberEntityRole(flags.MemberClusterNamespace).Name, metav1.GetOptions{})
				require.NoError(t, err)
				memberRules = role.Rules
			}

			for _, resource := range []string{"voyagerouters", "voyagerouters/finalizers", "voyagerouters/status"} {
				assert.False(t, grantsResource(memberRules, "ai.mongodb.com", resource), "the member role must not grant %s", resource)
			}
		})
	}
}

func TestClusterMongoDBRolesClusterRole_IsReadOnly(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags)
	require.NoError(t, EnsureMultiClusterResources(ctx, flags, clientMap))

	role := getClusterRole(t, ctx, clientMap, flags, buildClusterRoleMongoDBRole(flags.CentralClusterNamespace).Name)
	require.Len(t, role.Rules, 1)
	assert.Equal(t, []string{"clustermongodbroles"}, role.Rules[0].Resources)
	assert.ElementsMatch(t, []string{"get", "list", "watch"}, role.Rules[0].Verbs)
}

func grantsResource(rules []rbacv1.PolicyRule, apiGroup, resource string) bool {
	for _, rule := range rules {
		if slices.Contains(rule.APIGroups, apiGroup) && slices.Contains(rule.Resources, resource) {
			return true
		}
	}
	return false
}

func getClusterRole(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags, name string) rbacv1.ClusterRole {
	t.Helper()
	role, err := clientMap[flags.CentralCluster].RbacV1().ClusterRoles().Get(ctx, name, metav1.GetOptions{})
	require.NoError(t, err)
	return *role
}

func containsCertManagerRules(role rbacv1.ClusterRole) bool {
	for _, rule := range role.Rules {
		if slices.Contains(rule.APIGroups, "cert-manager.io") {
			return true
		}
	}
	return false
}

func TestPerformCleanup(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, true)
	flags.ClusterScoped = true

	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)
	require.NoError(t, err)

	t.Run("Resources get created with labels", func(t *testing.T) {
		assertMemberClusterRolesExist(t, ctx, clientMap, flags)
		assertMemberClusterNamespacesExist(t, ctx, clientMap, flags)
		assertCentralClusterNamespacesExist(t, ctx, clientMap, flags)
		assertServiceAccountsExist(t, ctx, clientMap, flags)
	})

	err = performCleanup(ctx, clientMap, flags)
	require.NoError(t, err)

	t.Run("Resources with labels are removed", func(t *testing.T) {
		assertMemberRolesDoNotExist(t, ctx, clientMap, flags)
		assertMemberClusterRolesDoNotExist(t, ctx, clientMap, flags)
		assertCentralRolesDoNotExist(t, ctx, clientMap, flags)
	})

	t.Run("Namespaces are preserved", func(t *testing.T) {
		assertMemberClusterNamespacesExist(t, ctx, clientMap, flags)
		assertCentralClusterNamespacesExist(t, ctx, clientMap, flags)
	})
}

func TestCreateKubeConfig_IsComposedOf_ServiceAccountTokens_InAllClusters(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags)

	err := EnsureMultiClusterResources(ctx, flags, clientMap)
	require.NoError(t, err)

	kubeConfig, err := readKubeConfig(ctx, clientMap[flags.CentralCluster], flags.CentralClusterNamespace)
	assert.NoError(t, err)

	assert.Equal(t, "Config", kubeConfig.Kind)
	assert.Equal(t, "v1", kubeConfig.ApiVersion)
	assert.Len(t, kubeConfig.Contexts, len(flags.MemberClusters))
	assert.Len(t, kubeConfig.Clusters, len(flags.MemberClusters))

	for i, kubeConfigCluster := range kubeConfig.Clusters {
		assert.Equal(t, flags.MemberClusters[i], kubeConfigCluster.Name, "Name of cluster should be set to the member clusters.")
		expectedCaBytes, err := readSecretKey(ctx, clientMap[flags.MemberClusters[i]], fmt.Sprintf("%s-token-secret", flags.ServiceAccount), flags.CentralClusterNamespace, "ca.crt")

		assert.NoError(t, err)
		assert.Contains(t, string(expectedCaBytes), flags.MemberClusters[i])
		assert.Equal(t, 0, bytes.Compare(expectedCaBytes, kubeConfigCluster.Cluster.CertificateAuthorityData), "CA should be read from Service Account token Secret.")
		assert.Equal(t, fmt.Sprintf("https://api.%s", flags.MemberClusters[i]), kubeConfigCluster.Cluster.Server, "Server should be correctly configured based on cluster name.")
	}

	for i, user := range kubeConfig.Users {
		tokenBytes, err := readSecretKey(ctx, clientMap[flags.MemberClusters[i]], fmt.Sprintf("%s-token-secret", flags.ServiceAccount), flags.CentralClusterNamespace, "token")
		assert.NoError(t, err)
		assert.Equal(t, flags.MemberClusters[i], user.Name, "User name should be the name of the cluster.")
		assert.Equal(t, string(tokenBytes), user.User.Token, "Token from the service account secret should be set.")
	}
}

func TestCreateKubeConfig_UsesCustomCA_WhenProvided(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)

	customCA := generateTestCAPEM(t, "custom-ca-for-member-cluster-0")
	flags.MemberClusterCAs = map[string][]byte{flags.MemberClusters[0]: customCA}

	clientMap := getClientResources(ctx, flags)
	err := EnsureMultiClusterResources(ctx, flags, clientMap)
	require.NoError(t, err)

	kubeConfig, err := readKubeConfig(ctx, clientMap[flags.CentralCluster], flags.CentralClusterNamespace)
	require.NoError(t, err)
	require.Len(t, kubeConfig.Clusters, len(flags.MemberClusters))

	assert.Equal(t, flags.MemberClusters[0], kubeConfig.Clusters[0].Name)
	assert.Equal(t, customCA, kubeConfig.Clusters[0].Cluster.CertificateAuthorityData, "The custom CA should replace the one from the Service Account token Secret.")

	for i := 1; i < len(flags.MemberClusters); i++ {
		expectedCaBytes, err := readSecretKey(ctx, clientMap[flags.MemberClusters[i]], fmt.Sprintf("%s-token-secret", flags.ServiceAccount), flags.CentralClusterNamespace, "ca.crt")
		require.NoError(t, err)
		assert.Equal(t, expectedCaBytes, kubeConfig.Clusters[i].Cluster.CertificateAuthorityData, "Clusters without a custom CA should keep the Service Account token Secret CA.")
	}
}

func TestReadExistingKubeConfigCAs(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)

	t.Run("NoKubeConfigSecretYet", func(t *testing.T) {
		cas, err := readExistingKubeConfigCAs(ctx, fake.NewSimpleClientset(), flags)
		require.NoError(t, err)
		assert.Empty(t, cas)
	})

	t.Run("CAsAreDecodedPerMemberCluster", func(t *testing.T) {
		kubeConfigBytes, err := yaml.Marshal(KubeConfigFile{Clusters: []KubeConfigClusterItem{
			{Name: flags.MemberClusters[0], Cluster: KubeConfigCluster{CertificateAuthorityData: []byte("custom-ca")}},
		}})
		require.NoError(t, err)

		clientset := fake.NewSimpleClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: KubeConfigSecretName, Namespace: flags.CentralClusterNamespace},
			Data:       map[string][]byte{KubeConfigSecretKey: kubeConfigBytes},
		})

		cas, err := readExistingKubeConfigCAs(ctx, clientset, flags)
		require.NoError(t, err)
		assert.Equal(t, map[string][]byte{flags.MemberClusters[0]: []byte("custom-ca")}, cas)
	})
}

func TestReplacedCustomCAWarnings(t *testing.T) {
	overriddenCluster := "member-cluster-0"
	serviceAccountTokens := map[string]corev1.Secret{}
	for _, clusterName := range []string{"member-cluster-0", "member-cluster-1", "member-cluster-2"} {
		serviceAccountTokens[clusterName] = corev1.Secret{Data: map[string][]byte{"ca.crt": []byte("sa-ca-" + clusterName)}}
	}

	tests := map[string]struct {
		existingCAs      map[string][]byte
		memberClusterCAs map[string][]byte
		expectedWarnings int
	}{
		"NoExistingKubeConfig": {
			existingCAs: nil,
		},
		"ExistingCAComesFromTheServiceAccountTokenSecret": {
			existingCAs: map[string][]byte{overriddenCluster: []byte("sa-ca-" + overriddenCluster)},
		},
		"MemberClusterIsNotInTheExistingKubeConfigYet": {
			existingCAs: map[string][]byte{"member-cluster-9": []byte("custom-ca")},
		},
		"ExistingKubeConfigHasNoCAForTheMemberCluster": {
			existingCAs: map[string][]byte{overriddenCluster: nil},
		},
		"ExistingCAWouldBeReplaced": {
			existingCAs:      map[string][]byte{overriddenCluster: []byte("custom-ca")},
			expectedWarnings: 1,
		},
		"ExistingCAIsKeptByPassingTheFlagAgain": {
			existingCAs:      map[string][]byte{overriddenCluster: []byte("custom-ca")},
			memberClusterCAs: map[string][]byte{overriddenCluster: []byte("custom-ca")},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			flags := testFlags(t, false)
			flags.MemberClusterCAs = tc.memberClusterCAs

			warnings := replacedCustomCAWarnings(tc.existingCAs, serviceAccountTokens, flags)

			require.Len(t, warnings, tc.expectedWarnings)
			if tc.expectedWarnings > 0 {
				assert.Contains(t, warnings[0], overriddenCluster)
				assert.Contains(t, warnings[0], "--member-cluster-ca")
			}
		})
	}
}

func TestParseMemberClusterCAs(t *testing.T) {
	memberClusters := []string{"member-cluster-0", "member-cluster-1"}

	dir := t.TempDir()
	ca0 := generateTestCAPEM(t, "ca-0")
	ca1 := generateTestCAPEM(t, "ca-1")
	ca0Path := writeTestFile(t, dir, "ca-0.pem", ca0)
	ca1Path := writeTestFile(t, dir, "ca-1.pem", ca1)
	notAPemPath := writeTestFile(t, dir, "not-a-cert.pem", []byte("this is not a certificate"))

	tests := []struct {
		name          string
		entries       []string
		expected      map[string][]byte
		expectedError string
	}{
		{
			name:     "no entries yields no overrides",
			entries:  nil,
			expected: nil,
		},
		{
			name:     "a single cluster is overridden",
			entries:  []string{"member-cluster-0=" + ca0Path},
			expected: map[string][]byte{"member-cluster-0": ca0},
		},
		{
			name:     "every cluster is overridden",
			entries:  []string{"member-cluster-0=" + ca0Path, "member-cluster-1=" + ca1Path},
			expected: map[string][]byte{"member-cluster-0": ca0, "member-cluster-1": ca1},
		},
		{
			name:          "an entry that does not parse is rejected",
			entries:       []string{"member-cluster-9=" + ca0Path},
			expectedError: "not one of the member clusters",
		},
		{
			name:          "the file does not exist",
			entries:       []string{"member-cluster-0=" + filepath.Join(dir, "does-not-exist.pem")},
			expectedError: "failed reading CA file",
		},
		{
			name:          "the file does not hold a usable CA",
			entries:       []string{"member-cluster-0=" + notAPemPath},
			expectedError: "for cluster 'member-cluster-0': no PEM encoded certificate found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cas, err := ParseMemberClusterCAs(tt.entries, memberClusters)

			if tt.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
				assert.Nil(t, cas, "No CAs should be returned alongside an error.")
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, cas)
		})
	}
}

func TestParseMemberClusterCAFlags(t *testing.T) {
	memberClusters := []string{"member-cluster-0", "member-cluster-1"}

	tests := []struct {
		name          string
		entries       []string
		expected      map[string]string
		expectedError string
	}{
		{
			name:     "a single cluster",
			entries:  []string{"member-cluster-0=/etc/ca-0.pem"},
			expected: map[string]string{"member-cluster-0": "/etc/ca-0.pem"},
		},
		{
			name:     "every cluster",
			entries:  []string{"member-cluster-0=/etc/ca-0.pem", "member-cluster-1=/etc/ca-1.pem"},
			expected: map[string]string{"member-cluster-0": "/etc/ca-0.pem", "member-cluster-1": "/etc/ca-1.pem"},
		},
		{
			name:     "surrounding whitespace is trimmed",
			entries:  []string{" member-cluster-0 = /etc/ca-0.pem "},
			expected: map[string]string{"member-cluster-0": "/etc/ca-0.pem"},
		},
		{
			name:          "the separator is missing",
			entries:       []string{"/etc/ca-0.pem"},
			expectedError: "expected format <member-cluster-name>=<path-to-pem-file>",
		},
		{
			name:          "the cluster name is empty",
			entries:       []string{"=/etc/ca-0.pem"},
			expectedError: "expected format <member-cluster-name>=<path-to-pem-file>",
		},
		{
			name:          "the path is empty",
			entries:       []string{"member-cluster-0="},
			expectedError: "expected format <member-cluster-name>=<path-to-pem-file>",
		},
		{
			name:          "the cluster is not a member cluster",
			entries:       []string{"member-cluster-9=/etc/ca-9.pem"},
			expectedError: "member-cluster-ca refers to cluster 'member-cluster-9' which is not one of the member clusters",
		},
		{
			name:          "the same cluster is given twice",
			entries:       []string{"member-cluster-0=/etc/ca-0.pem", "member-cluster-0=/etc/ca-1.pem"},
			expectedError: "member-cluster-ca specified more than once for cluster 'member-cluster-0'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caPaths, err := parseMemberClusterCAFlags(tt.entries, memberClusters)

			if tt.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
				assert.Nil(t, caPaths, "No paths should be returned alongside an error.")
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, caPaths)
		})
	}
}

func TestValidateCAPEM(t *testing.T) {
	ca := generateTestCAPEM(t, "ca-0")
	privateKey := generateTestPrivateKeyPEM(t)

	tests := []struct {
		name          string
		caPEM         []byte
		expectedError string
	}{
		{
			name:  "a single CA certificate",
			caPEM: ca,
		},
		{
			name:  "a chain of CA certificates",
			caPEM: concatPEMs(ca, generateTestCAPEM(t, "ca-1")),
		},
		{
			name:          "a CA certificate followed by its private key",
			caPEM:         concatPEMs(ca, privateKey),
			expectedError: "found a private key (EC PRIVATE KEY block), pass certificates only",
		},
		{
			name:          "a private key followed by a CA certificate",
			caPEM:         concatPEMs(privateKey, ca),
			expectedError: "found a private key (EC PRIVATE KEY block), pass certificates only",
		},
		{
			name:          "only a private key",
			caPEM:         privateKey,
			expectedError: "found a private key (EC PRIVATE KEY block), pass certificates only",
		},
		{
			name:          "not a PEM encoded file",
			caPEM:         []byte("this is not a certificate"),
			expectedError: "no PEM encoded certificate found",
		},
		{
			name:          "an empty file",
			caPEM:         nil,
			expectedError: "no PEM encoded certificate found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateCAPEM(tt.caPEM)

			if tt.expectedError == "" {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectedError)
		})
	}
}

func TestKubeConfigSecret_IsCreated_InCentralCluster(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags)

	err := EnsureMultiClusterResources(ctx, flags, clientMap)
	require.NoError(t, err)

	centralClusterClient := clientMap[flags.CentralCluster]
	kubeConfigSecret, err := centralClusterClient.CoreV1().Secrets(flags.CentralClusterNamespace).Get(ctx, KubeConfigSecretName, metav1.GetOptions{})

	assert.NoError(t, err)
	assert.NotNil(t, kubeConfigSecret)
}

func TestKubeConfigSecret_IsNotCreated_InMemberClusters(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags)

	err := EnsureMultiClusterResources(ctx, flags, clientMap)
	require.NoError(t, err)

	for _, memberCluster := range flags.MemberClusters {
		memberClient := clientMap[memberCluster]
		kubeConfigSecret, err := memberClient.CoreV1().Secrets(flags.CentralClusterNamespace).Get(ctx, KubeConfigSecretName, metav1.GetOptions{})
		assert.True(t, errors.IsNotFound(err))
		assert.Equal(t, &corev1.Secret{}, kubeConfigSecret)
	}
}

func TestChangingOneServiceAccountToken_ChangesOnlyThatEntry_InKubeConfig(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)
	clientMap := getClientResources(ctx, flags)

	err := EnsureMultiClusterResources(ctx, flags, clientMap)
	require.NoError(t, err)

	kubeConfigBefore, err := readKubeConfig(ctx, clientMap[flags.CentralCluster], flags.CentralClusterNamespace)
	assert.NoError(t, err)

	firstClusterClient := clientMap[flags.MemberClusters[0]]

	// simulate a service account token changing, re-running the script should leave the other clusters unchanged.
	newServiceAccountToken := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-token-secret", flags.ServiceAccount),
			Namespace: flags.CentralClusterNamespace,
		},
		Data: map[string][]byte{
			"token":  []byte("new-token-data"),
			"ca.crt": []byte("new-ca-crt"),
		},
	}

	_, err = firstClusterClient.CoreV1().Secrets(flags.CentralClusterNamespace).Update(ctx, &newServiceAccountToken, metav1.UpdateOptions{})
	assert.NoError(t, err)

	flags.CreateServiceAccountSecrets = false
	err = EnsureMultiClusterResources(ctx, flags, clientMap)
	require.NoError(t, err)

	kubeConfigAfter, err := readKubeConfig(ctx, clientMap[flags.CentralCluster], flags.CentralClusterNamespace)
	assert.NoError(t, err)

	assert.NotEqual(t, kubeConfigBefore.Users[0], kubeConfigAfter.Users[0], "Cluster 0 users should have been modified.")
	assert.NotEqual(t, kubeConfigBefore.Clusters[0], kubeConfigAfter.Clusters[0], "Cluster 1 clusters should have been modified")

	assert.Equal(t, "new-token-data", kubeConfigAfter.Users[0].User.Token, "first user token should have been updated.")
	assert.Equal(t, []byte("new-ca-crt"), kubeConfigAfter.Clusters[0].Cluster.CertificateAuthorityData, "CA for cluster 0 should have been updated.")

	assert.Equal(t, kubeConfigBefore.Users[1], kubeConfigAfter.Users[1], "Cluster 1 users should have remained unchanged")
	assert.Equal(t, kubeConfigBefore.Clusters[1], kubeConfigAfter.Clusters[1], "Cluster 1 clusters should have remained unchanged")

	assert.Equal(t, kubeConfigBefore.Users[2], kubeConfigAfter.Users[2], "Cluster 2 users should have remained unchanged")
	assert.Equal(t, kubeConfigBefore.Clusters[2], kubeConfigAfter.Clusters[2], "Cluster 2 clusters should have remained unchanged")
}

func TestGetMemberClusterApiServerUrls(t *testing.T) {
	t.Run("Test comma separated string returns correct values", func(t *testing.T) {
		kubeconfig, err := clientcmd.Load([]byte(testKubeconfig))
		assert.NoError(t, err)

		apiUrls, err := GetMemberClusterApiServerUrls(kubeconfig, []string{"member-cluster-0", "member-cluster-1", "member-cluster-2"})
		assert.Nil(t, err)
		assert.Len(t, apiUrls, 3)
		assert.Equal(t, apiUrls[0], "https://api.member-cluster-0")
		assert.Equal(t, apiUrls[1], "https://api.member-cluster-1")
		assert.Equal(t, apiUrls[2], "https://api.member-cluster-2")
	})

	t.Run("Test missing cluster lookup returns error", func(t *testing.T) {
		kubeconfig, err := clientcmd.Load([]byte(testKubeconfig))
		assert.NoError(t, err)

		_, err = GetMemberClusterApiServerUrls(kubeconfig, []string{"member-cluster-0", "member-cluster-1", "member-cluster-missing"})
		assert.Error(t, err)
	})
}

func TestMemberClusterUris(t *testing.T) {
	ctx := context.Background()
	t.Run("Uses server values set in CommonFlags", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		flags := testFlags(t, false)
		flags.MemberClusterApiServerUrls = []string{"cluster1-url", "cluster2-url", "cluster3-url"}
		clientMap := getClientResources(ctx, flags)

		err := EnsureMultiClusterResources(ctx, flags, clientMap)
		require.NoError(t, err)

		kubeConfig, err := readKubeConfig(ctx, clientMap[flags.CentralCluster], flags.CentralClusterNamespace)
		assert.NoError(t, err)

		for i, c := range kubeConfig.Clusters {
			assert.Equal(t, flags.MemberClusterApiServerUrls[i], c.Cluster.Server)
		}

		assert.NoError(t, err)
	})
}

func TestReplaceClusterMembersConfigMap(t *testing.T) {
	ctx := context.Background()
	flags := testFlags(t, false)

	clientMap := getClientResources(ctx, flags)
	client := clientMap[flags.CentralCluster]

	{
		flags.MemberClusters = []string{"member-1", "member-2", "member-3", "member-4"}
		err := ReplaceClusterMembersConfigMap(ctx, client, flags)
		assert.NoError(t, err)

		cm, err := client.CoreV1().ConfigMaps(flags.CentralClusterNamespace).Get(ctx, DefaultOperatorConfigMapName, metav1.GetOptions{})
		assert.NoError(t, err)

		expected := map[string]string{}
		for _, cluster := range flags.MemberClusters {
			expected[cluster] = ""
		}
		assert.Equal(t, cm.Data, expected)
	}

	{
		flags.MemberClusters = []string{"member-1", "member-2"}
		_ = ReplaceClusterMembersConfigMap(ctx, client, flags)
		cm, err := client.CoreV1().ConfigMaps(flags.CentralClusterNamespace).Get(ctx, DefaultOperatorConfigMapName, metav1.GetOptions{})
		assert.NoError(t, err)

		expected := map[string]string{}
		for _, cluster := range flags.MemberClusters {
			expected[cluster] = ""
		}

		assert.Equal(t, cm.Data, expected)
	}
}

// TestPrintingOutRolesServiceAccountsAndRoleBindings is not an ordinary test. It updates the RBAC samples in the
// samples/multi-cluster-cli-gitops/resources/rbac directory. By default, this test is not executed. If you indent to run
// it, please set EXPORT_RBAC_SAMPLES variable to "true".
func TestPrintingOutRolesServiceAccountsAndRoleBindings(t *testing.T) {
	ctx := context.Background()
	if os.Getenv("EXPORT_RBAC_SAMPLES") != "true" { // nolint:forbidigo
		t.Skip("Skipping as EXPORT_RBAC_SAMPLES is false")
	}

	flags := testFlags(t, false)
	flags.ClusterScoped = true
	flags.InstallDatabaseRoles = true

	{
		sb := &strings.Builder{}
		clientMap := getClientResources(ctx, flags)
		_ = EnsureMultiClusterResources(ctx, flags, clientMap)

		cr, err := clientMap[flags.CentralCluster].RbacV1().ClusterRoles().List(ctx, metav1.ListOptions{})
		assert.NoError(t, err)
		crb, err := clientMap[flags.CentralCluster].RbacV1().ClusterRoleBindings().List(ctx, metav1.ListOptions{})
		assert.NoError(t, err)
		sa, _ := clientMap[flags.CentralCluster].CoreV1().ServiceAccounts(flags.CentralClusterNamespace).List(ctx, metav1.ListOptions{})

		sb = marshalToYaml(t, sb, "Central Cluster, cluster-scoped resources", "rbac.authorization.k8s.io/v1", "ClusterRole", cr.Items)
		sb = marshalToYaml(t, sb, "Central Cluster, cluster-scoped resources", "rbac.authorization.k8s.io/v1", "ClusterRoleBinding", crb.Items)
		sb = marshalToYaml(t, sb, "Central Cluster, cluster-scoped resources", "v1", "ServiceAccount", sa.Items)

		err = os.WriteFile("../../../public/samples/multi-cluster-cli-gitops/resources/rbac/cluster_scoped_central_cluster.yaml", []byte(sb.String()), os.ModePerm)
		assert.NoError(t, err)
	}

	{
		sb := &strings.Builder{}
		clientMap := getClientResources(ctx, flags)
		_ = EnsureMultiClusterResources(ctx, flags, clientMap)

		cr, err := clientMap[flags.MemberClusters[0]].RbacV1().ClusterRoles().List(ctx, metav1.ListOptions{})
		assert.NoError(t, err)
		crb, err := clientMap[flags.MemberClusters[0]].RbacV1().ClusterRoleBindings().List(ctx, metav1.ListOptions{})
		assert.NoError(t, err)
		sa, _ := clientMap[flags.MemberClusters[0]].CoreV1().ServiceAccounts(flags.MemberClusterNamespace).List(ctx, metav1.ListOptions{})

		sb = marshalToYaml(t, sb, "Member Cluster, cluster-scoped resources", "rbac.authorization.k8s.io/v1", "ClusterRole", cr.Items)
		sb = marshalToYaml(t, sb, "Member Cluster, cluster-scoped resources", "rbac.authorization.k8s.io/v1", "ClusterRoleBinding", crb.Items)
		sb = marshalToYaml(t, sb, "Member Cluster, cluster-scoped resources", "v1", "ServiceAccount", sa.Items)

		err = os.WriteFile("../../../public/samples/multi-cluster-cli-gitops/resources/rbac/cluster_scoped_member_cluster.yaml", []byte(sb.String()), os.ModePerm)
		assert.NoError(t, err)
	}

	{
		sb := &strings.Builder{}
		flags.ClusterScoped = false

		clientMap := getClientResources(ctx, flags)
		_ = EnsureMultiClusterResources(ctx, flags, clientMap)

		r, err := clientMap[flags.CentralCluster].RbacV1().Roles(flags.CentralClusterNamespace).List(ctx, metav1.ListOptions{})
		assert.NoError(t, err)
		rb, err := clientMap[flags.CentralCluster].RbacV1().RoleBindings(flags.CentralClusterNamespace).List(ctx, metav1.ListOptions{})
		assert.NoError(t, err)
		sa, _ := clientMap[flags.CentralCluster].CoreV1().ServiceAccounts(flags.CentralClusterNamespace).List(ctx, metav1.ListOptions{})

		sb = marshalToYaml(t, sb, "Central Cluster, namespace-scoped resources", "rbac.authorization.k8s.io/v1", "Role", r.Items)
		sb = marshalToYaml(t, sb, "Central Cluster, namespace-scoped resources", "rbac.authorization.k8s.io/v1", "RoleBinding", rb.Items)
		sb = marshalToYaml(t, sb, "Central Cluster, namespace-scoped resources", "v1", "ServiceAccount", sa.Items)

		err = os.WriteFile("../../../public/samples/multi-cluster-cli-gitops/resources/rbac/namespace_scoped_central_cluster.yaml", []byte(sb.String()), os.ModePerm)
		assert.NoError(t, err)
	}

	{
		sb := &strings.Builder{}
		flags.ClusterScoped = false

		clientMap := getClientResources(ctx, flags)
		_ = EnsureMultiClusterResources(ctx, flags, clientMap)

		r, err := clientMap[flags.MemberClusters[0]].RbacV1().Roles(flags.MemberClusterNamespace).List(ctx, metav1.ListOptions{})
		assert.NoError(t, err)
		rb, err := clientMap[flags.MemberClusters[0]].RbacV1().RoleBindings(flags.MemberClusterNamespace).List(ctx, metav1.ListOptions{})
		assert.NoError(t, err)
		sa, _ := clientMap[flags.MemberClusters[0]].CoreV1().ServiceAccounts(flags.MemberClusterNamespace).List(ctx, metav1.ListOptions{})

		sb = marshalToYaml(t, sb, "Member Cluster, namespace-scoped resources", "rbac.authorization.k8s.io/v1", "Role", r.Items)
		sb = marshalToYaml(t, sb, "Member Cluster, namespace-scoped resources", "rbac.authorization.k8s.io/v1", "RoleBinding", rb.Items)
		sb = marshalToYaml(t, sb, "Member Cluster, namespace-scoped resources", "v1", "ServiceAccount", sa.Items)

		err = os.WriteFile("../../../public/samples/multi-cluster-cli-gitops/resources/rbac/namespace_scoped_member_cluster.yaml", []byte(sb.String()), os.ModePerm)
		assert.NoError(t, err)
	}
}

func marshalToYaml[T any](t *testing.T, sb *strings.Builder, comment string, apiVersion string, kind string, items []T) *strings.Builder {
	fmt.Fprintf(sb, "# %s\n", comment)
	for _, cr := range items {
		fmt.Fprintf(sb, "apiVersion: %s\n", apiVersion)
		fmt.Fprintf(sb, "kind: %s\n", kind)
		marshalledBytes, err := yaml.Marshal(cr)
		assert.NoError(t, err)
		sb.WriteString(string(marshalledBytes))
		sb.WriteString("\n---\n")
	}
	return sb
}

func TestConvertToSet(t *testing.T) {
	type args struct {
		memberClusters []string
		cm             *corev1.ConfigMap
	}
	tests := []struct {
		name     string
		args     args
		expected map[string]string
	}{
		{
			name: "new members",
			args: args{
				memberClusters: []string{"kind-1", "kind-2", "kind-3"},
				cm:             &corev1.ConfigMap{Data: map[string]string{}},
			},
			expected: map[string]string{"kind-1": "", "kind-2": "", "kind-3": ""},
		},
		{
			name: "one override and one new",
			args: args{
				memberClusters: []string{"kind-1", "kind-2", "kind-3"},
				cm:             &corev1.ConfigMap{Data: map[string]string{"kind-1": "", "kind-0": ""}},
			},
			expected: map[string]string{"kind-1": "", "kind-2": "", "kind-3": "", "kind-0": ""},
		},
		{
			name: "one new ones",
			args: args{
				memberClusters: []string{},
				cm:             &corev1.ConfigMap{Data: map[string]string{"kind-1": "", "kind-0": ""}},
			},
			expected: map[string]string{"kind-1": "", "kind-0": ""},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addToSet(tt.args.memberClusters, tt.args.cm)
			assert.Equal(t, tt.expected, tt.args.cm.Data)
		})
	}
}

// assertMemberClusterNamespacesExist asserts the Namespace in the member clusters exists.
func assertMemberClusterNamespacesExist(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags) {
	for _, clusterName := range flags.MemberClusters {
		client := clientMap[clusterName]
		ns, err := client.CoreV1().Namespaces().Get(ctx, flags.MemberClusterNamespace, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.NotNil(t, ns)
		assert.Equal(t, flags.MemberClusterNamespace, ns.Name)
		assert.Equal(t, ns.Labels, multiClusterLabels())
	}
}

// assertCentralClusterNamespacesExist asserts the Namespace in the central cluster exists.
func assertCentralClusterNamespacesExist(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags) {
	client := clientMap[flags.CentralCluster]
	ns, err := client.CoreV1().Namespaces().Get(ctx, flags.CentralClusterNamespace, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotNil(t, ns)
	assert.Equal(t, flags.CentralClusterNamespace, ns.Name)
	assert.Equal(t, ns.Labels, multiClusterLabels())
}

// assertServiceAccountsAreCorrect asserts the ServiceAccounts are created as expected.
func assertServiceAccountsExist(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags) {
	for _, clusterName := range flags.MemberClusters {
		client := clientMap[clusterName]
		sa, err := client.CoreV1().ServiceAccounts(flags.CentralClusterNamespace).Get(ctx, flags.ServiceAccount, metav1.GetOptions{})
		require.NoError(t, err)
		assert.NotNil(t, sa)
		assert.Equal(t, flags.ServiceAccount, sa.Name)
		assert.Equal(t, sa.Labels, multiClusterLabels())
	}

	client := clientMap[flags.CentralCluster]
	sa, err := client.CoreV1().ServiceAccounts(flags.CentralClusterNamespace).Get(ctx, flags.ServiceAccount, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotNil(t, sa)
	assert.Equal(t, flags.ServiceAccount, sa.Name)
	assert.Equal(t, sa.Labels, multiClusterLabels())
}

// assertDatabaseRolesExist asserts the DatabaseRoles are created as expected.
func assertDatabaseRolesExist(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags) {
	for _, clusterName := range flags.MemberClusters {
		client := clientMap[clusterName]

		// appDB service account
		sa, err := client.CoreV1().ServiceAccounts(flags.MemberClusterNamespace).Get(ctx, AppdbServiceAccount, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, sa)
		assert.Equal(t, sa.Labels, multiClusterLabels())

		// database pods service account
		sa, err = client.CoreV1().ServiceAccounts(flags.MemberClusterNamespace).Get(ctx, DatabasePodsServiceAccount, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, sa)
		assert.Equal(t, sa.Labels, multiClusterLabels())

		// ops manager service account
		sa, err = client.CoreV1().ServiceAccounts(flags.MemberClusterNamespace).Get(ctx, OpsManagerServiceAccount, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, sa)
		assert.Equal(t, sa.Labels, multiClusterLabels())

		// appdb role
		r, err := client.RbacV1().Roles(flags.MemberClusterNamespace).Get(ctx, AppdbRole, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, r)
		assert.Equal(t, r.Labels, multiClusterLabels())
		assert.Equal(t, []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"secrets"},
				Verbs:     []string{"get"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{"pods"},
				Verbs:     []string{"patch", "delete", "get"},
			},
		}, r.Rules)

		// appdb rolebinding
		rb, err := client.RbacV1().RoleBindings(flags.MemberClusterNamespace).Get(ctx, AppdbRoleBinding, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotNil(t, r)
		assert.Equal(t, rb.Labels, multiClusterLabels())
		assert.Equal(t, []rbacv1.Subject{
			{
				Kind: "ServiceAccount",
				Name: AppdbServiceAccount,
			},
		}, rb.Subjects)
		assert.Equal(t, rbacv1.RoleRef{
			Kind: "Role",
			Name: AppdbRole,
		}, rb.RoleRef)

		sa, err = client.CoreV1().ServiceAccounts(flags.MemberClusterNamespace).Get(ctx, MetricsForwarderName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, multiClusterLabels(), sa.Labels)

		r, err = client.RbacV1().Roles(flags.MemberClusterNamespace).Get(ctx, MetricsForwarderName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, metricsForwarderRoleRules(), r.Rules)

		rb, err = client.RbacV1().RoleBindings(flags.MemberClusterNamespace).Get(ctx, MetricsForwarderName, metav1.GetOptions{})
		require.NoError(t, err)
		assert.Equal(t, []rbacv1.Subject{{Kind: "ServiceAccount", Name: MetricsForwarderName}}, rb.Subjects)
		assert.Equal(t, rbacv1.RoleRef{Kind: "Role", Name: MetricsForwarderName}, rb.RoleRef)
	}
}

// assertMemberClusterRolesExist should be used when member cluster cluster roles should exist.
func assertMemberClusterRolesExist(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags) {
	assertClusterRoles(t, ctx, clientMap, flags, true, true, clusterTypeMember)
}

// assertMemberClusterRolesDoNotExist should be used when member cluster cluster roles should not exist.
func assertMemberClusterRolesDoNotExist(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags) {
	assertClusterRoles(t, ctx, clientMap, flags, false, false, clusterTypeCentral)
}

// assertClusterRoles should be used to assert the existence of member-cluster cluster roles. The boolean
// shouldExist should be true for roles existing, and false for cluster roles not existing.
// telemetryShouldExist should be true for roles existing, and false for cluster roles not existing.
func assertClusterRoles(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags, clusterScopeShouldExist bool, telemetryShouldExist bool, clusterType clusterType) {
	var expectedClusterRole rbacv1.ClusterRole
	if clusterType == clusterTypeCentral {
		expectedClusterRole = buildCentralEntityClusterRole(flags.CreateManagedCertificateRoles)
	} else {
		expectedClusterRole = buildMemberEntityClusterRole()
	}
	assertClusterRoleMembers(t, ctx, clientMap, flags, clusterScopeShouldExist, expectedClusterRole)
	assertClusterRoleCentral(t, ctx, clientMap, flags, clusterScopeShouldExist, expectedClusterRole)

	expectedClusterRoleTelemetry := buildClusterRoleTelemetry()
	assertClusterRoleMembers(t, ctx, clientMap, flags, telemetryShouldExist, expectedClusterRoleTelemetry)
	assertClusterRoleCentral(t, ctx, clientMap, flags, telemetryShouldExist, expectedClusterRoleTelemetry)
}

func assertClusterRoleCentral(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags, shouldExist bool, expectedClusterRole rbacv1.ClusterRole) {
	clusterRole, err := clientMap[flags.CentralCluster].RbacV1().ClusterRoles().Get(ctx, expectedClusterRole.Name, metav1.GetOptions{})
	if shouldExist {
		assert.Nil(t, err)
		assert.NotNil(t, clusterRole)
	} else {
		assert.Error(t, err)
	}
}

func assertClusterRoleMembers(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags, shouldExist bool, expectedClusterRole rbacv1.ClusterRole) {
	for _, clusterName := range flags.MemberClusters {
		client := clientMap[clusterName]
		role, err := client.RbacV1().ClusterRoles().Get(ctx, expectedClusterRole.Name, metav1.GetOptions{})
		if shouldExist {
			assert.NoError(t, err)
			assert.NotNil(t, role)
			assert.Equal(t, expectedClusterRole, *role)
		} else {
			assert.Error(t, err)
			assert.Equal(t, &rbacv1.ClusterRole{}, role)
		}
	}
}

// assertMemberRolesExist should be used when member cluster roles should exist.
func assertMemberRolesExist(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags) {
	assertMemberRolesAreCorrect(t, ctx, clientMap, flags, true)
}

// assertMemberRolesDoNotExist should be used when member cluster roles should not exist.
func assertMemberRolesDoNotExist(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags) {
	assertMemberRolesAreCorrect(t, ctx, clientMap, flags, false)
}

// assertMemberRolesAreCorrect should be used to assert the existence of member cluster roles. The boolean
// shouldExist should be true for roles existing, and false for roles not existing.
func assertMemberRolesAreCorrect(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags, shouldExist bool) {
	expectedRole := buildMemberEntityRole(flags.MemberClusterNamespace)

	for _, clusterName := range flags.MemberClusters {
		client := clientMap[clusterName]
		role, err := client.RbacV1().Roles(flags.MemberClusterNamespace).Get(ctx, expectedRole.Name, metav1.GetOptions{})
		if shouldExist {
			assert.NoError(t, err)
			assert.NotNil(t, role)
			assert.Equal(t, expectedRole, *role)
		} else {
			assert.Error(t, err)
			assert.Equal(t, &rbacv1.Role{}, role)
		}
	}
}

// assertCentralRolesExist should be used when central cluster roles should exist.
func assertCentralRolesExist(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags) {
	assertCentralRolesAreCorrect(t, ctx, clientMap, flags, true)
}

// assertCentralRolesDoNotExist should be used when central cluster roles should not exist.
func assertCentralRolesDoNotExist(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags) {
	assertCentralRolesAreCorrect(t, ctx, clientMap, flags, false)
}

// assertCentralRolesAreCorrect should be used to assert the existence of central cluster roles. The boolean
// shouldExist should be true for roles existing, and false for roles not existing.
func assertCentralRolesAreCorrect(t *testing.T, ctx context.Context, clientMap map[string]KubeClient, flags Flags, shouldExist bool) {
	client := clientMap[flags.CentralCluster]

	// should never have a cluster role
	clusterRole := buildCentralEntityClusterRole(flags.CreateManagedCertificateRoles)
	cr, err := client.RbacV1().ClusterRoles().Get(ctx, clusterRole.Name, metav1.GetOptions{})

	assert.True(t, errors.IsNotFound(err))
	assert.Equal(t, &rbacv1.ClusterRole{}, cr)

	expectedRole := buildCentralEntityRole(flags.CentralClusterNamespace, flags.CreateManagedCertificateRoles)
	role, err := client.RbacV1().Roles(flags.CentralClusterNamespace).Get(ctx, expectedRole.Name, metav1.GetOptions{})

	if shouldExist {
		assert.NoError(t, err, "should always create a role for central cluster")
		assert.NotNil(t, role)
		assert.Equal(t, expectedRole, *role)
	} else {
		assert.Error(t, err)
		assert.Equal(t, &rbacv1.Role{}, role)
	}
}

// resourceType indicates a type of resource that is created during the tests.
type resourceType string

var (
	serviceAccountResourceType resourceType = "ServiceAccount"
	namespaceResourceType      resourceType = "Namespace"
	roleResourceType           resourceType = "Role"
)

// getClientResources returns a map of cluster name to fake.Clientset
func getClientResources(ctx context.Context, flags Flags, resourceTypes ...resourceType) map[string]KubeClient {
	clientMap := make(map[string]KubeClient)

	for _, clusterName := range flags.MemberClusters {
		if clusterName == flags.CentralCluster {
			continue
		}
		clientMap[clusterName] = NewKubeClientContainer(nil, newFakeClientset(ctx, clusterName, nil), nil)
	}
	clientMap[flags.CentralCluster] = NewKubeClientContainer(nil, newFakeClientset(ctx, flags.CentralCluster, nil), nil)

	return clientMap
}

func newFakeClientset(ctx context.Context, clusterName string, resources []runtime.Object) *fake.Clientset {
	clientset := fake.NewSimpleClientset(resources...)
	informerFactory := informers.NewSharedInformerFactory(clientset, time.Second)
	secretInformer := informerFactory.Core().V1().Secrets().Informer()
	_, err := secretInformer.AddEventHandler(&cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			s := obj.(*corev1.Secret).DeepCopy()
			// simulate populating the service account secret token data into the secret
			// it's done automatically by k8s
			onSecretCreate(s, clusterName, clientset, ctx)
		},
	})

	informerFactory.Start(ctx.Done())
	informerFactory.WaitForCacheSync(ctx.Done())

	if err != nil {
		panic(fmt.Errorf("%w", err))
	}

	return clientset
}

func onSecretCreate(s *corev1.Secret, clusterName string, clientset *fake.Clientset, ctx context.Context) {
	// simulate populating the service account secret token data into the secret
	// it's done automatically by k8s
	if s.Type == corev1.SecretTypeServiceAccountToken {
		// random delay to ensure the code is polling for the data set by k8s
		time.Sleep(time.Millisecond * time.Duration(1+rand.Intn(5)))
		if s.Data == nil {
			s.Data = map[string][]byte{}
		}
		s.Data["ca.crt"] = fmt.Appendf(nil, "ca.crt: %s", clusterName)
		s.Data["token"] = fmt.Appendf(nil, "token: %s", clusterName)
		if _, err := clientset.CoreV1().Secrets(s.Namespace).Update(ctx, s, metav1.UpdateOptions{}); err != nil {
			panic(err)
		}
	}
}

// readSecretKey reads a key from a Secret in the given namespace with the given name.
func readSecretKey(ctx context.Context, client KubeClient, secretName, namespace, key string) ([]byte, error) {
	tokenSecret, err := client.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return tokenSecret.Data[key], nil
}

// readKubeConfig reads the KubeConfig file from the secret in the given cluster and namespace.
func readKubeConfig(ctx context.Context, client KubeClient, namespace string) (KubeConfigFile, error) {
	kubeConfigSecret, err := client.CoreV1().Secrets(namespace).Get(ctx, KubeConfigSecretName, metav1.GetOptions{})
	if err != nil {
		return KubeConfigFile{}, err
	}

	kubeConfigBytes := kubeConfigSecret.Data[KubeConfigSecretKey]
	result := KubeConfigFile{}
	if err := yaml.Unmarshal(kubeConfigBytes, &result); err != nil {
		return KubeConfigFile{}, err
	}

	return result, nil
}

// generateTestCAPEM returns a self signed, PEM encoded CA certificate. It is generated rather than
// hardcoded so the fixture is always accepted by x509.CertPool.AppendCertsFromPEM, which is what
// both ParseMemberClusterCAs and the Operator's member cluster health checker rely on.
func generateTestCAPEM(t *testing.T, commonName string) []byte {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)

	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour * 24),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(cryptorand.Reader, &template, &template, &key.PublicKey, key)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// generateTestPrivateKeyPEM returns a PEM encoded EC private key, standing in for the server key a
// TLS terminator keeps alongside its certificate in a single bundle file.
func generateTestPrivateKeyPEM(t *testing.T) []byte {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)

	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
}

// concatPEMs joins PEM blocks into the single bundle file a user would pass on the command line.
func concatPEMs(pems ...[]byte) []byte {
	var bundle []byte
	for _, p := range pems {
		bundle = append(bundle, p...)
	}
	return bundle
}

func writeTestFile(t *testing.T, dir, name string, contents []byte) string {
	t.Helper()

	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, contents, 0o600))
	return path
}

func TestManagedCertificateRulesAreCentralOnly(t *testing.T) {
	hasCertManagerRule := func(rules []rbacv1.PolicyRule) bool {
		for _, rule := range rules {
			if slices.Contains(rule.APIGroups, "cert-manager.io") {
				return true
			}
		}
		return false
	}

	hasCertificatesStatusRule := func(rules []rbacv1.PolicyRule) bool {
		for _, rule := range rules {
			if slices.Contains(rule.Resources, "certificates/status") &&
				slices.Contains(rule.Verbs, "update") &&
				slices.Contains(rule.Verbs, "patch") {
				return true
			}
		}
		return false
	}

	assert.False(t, hasCertManagerRule(getManagedCertificateRules(false)), "rule must be absent when not requested")
	assert.True(t, hasCertManagerRule(getManagedCertificateRules(true)), "rule must be present when requested")
	assert.False(t, hasCertificatesStatusRule(getManagedCertificateRules(false)), "status rule must be absent when not requested")
	assert.True(t, hasCertificatesStatusRule(getManagedCertificateRules(true)), "status rule must allow update and patch")

	// The member roles must never carry it, whatever the flag says.
	assert.False(t, hasCertManagerRule(buildMemberEntityRole("mongodb").Rules), "member role must not have the rule")
	assert.False(t, hasCertManagerRule(buildMemberEntityClusterRole().Rules), "member cluster role must not have the rule")

	// The central roles carry it only when the flag is set.
	assert.False(t, hasCertManagerRule(buildCentralEntityRole("mongodb", false).Rules), "central role: absent when off")
	assert.True(t, hasCertManagerRule(buildCentralEntityRole("mongodb", true).Rules), "central role: present when on")
	assert.False(t, hasCertManagerRule(buildCentralEntityClusterRole(false).Rules), "central cluster role: absent when off")
	assert.True(t, hasCertManagerRule(buildCentralEntityClusterRole(true).Rules), "central cluster role: present when on")
}
