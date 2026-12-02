package operator

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/role"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/om"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/deployment"
	"github.com/mongodb/mongodb-kubernetes/controllers/om/process"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connection"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/project"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/workflow"
	"github.com/mongodb/mongodb-kubernetes/pkg/agentVersionManagement"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	"github.com/mongodb/mongodb-kubernetes/pkg/featuregate"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
)

const OperatorNamespace = "operatorNs"

func init() {
	util.OperatorVersion = "9.9.9-test"
	_ = os.Setenv(util.CurrentNamespace, OperatorNamespace) // nolint:forbidigo
}

func TestEnsureTagAdded(t *testing.T) {
	ctx := context.Background()
	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)

	// normal tag
	err := connection.EnsureTagAdded(ctx, mockOm, mockOm.FindGroup(om.TestGroupName), "myTag", zap.S())
	assert.NoError(t, err)

	// long tag
	err = connection.EnsureTagAdded(ctx, mockOm, mockOm.FindGroup(om.TestGroupName), "LOOKATTHISTRINGTHATISTOOLONGFORTHEFIELD", zap.S())
	assert.NoError(t, err)

	expected := []string{"EXTERNALLY_MANAGED_BY_KUBERNETES", "MY-NAMESPACE", "MYTAG", "LOOKATTHISTRINGTHATISTOOLONGFORT"}
	assert.Equal(t, expected, mockOm.FindGroup(om.TestGroupName).Tags)
}

func TestEnsureTagAddedDuplicates(t *testing.T) {
	ctx := context.Background()
	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	opsManagerController := NewReconcileCommonController(ctx, kubeClient, nil)

	mockOm, _ := prepareConnection(ctx, opsManagerController, omConnectionFactory.GetConnectionFunc, t)
	err := connection.EnsureTagAdded(ctx, mockOm, mockOm.FindGroup(om.TestGroupName), "MYTAG", zap.S())
	assert.NoError(t, err)
	err = connection.EnsureTagAdded(ctx, mockOm, mockOm.FindGroup(om.TestGroupName), "MYTAG", zap.S())
	assert.NoError(t, err)
	err = connection.EnsureTagAdded(ctx, mockOm, mockOm.FindGroup(om.TestGroupName), "MYOTHERTAG", zap.S())
	assert.NoError(t, err)
	expected := []string{"EXTERNALLY_MANAGED_BY_KUBERNETES", "MY-NAMESPACE", "MYTAG", "MYOTHERTAG"}
	assert.Equal(t, expected, mockOm.FindGroup(om.TestGroupName).Tags)
}

func TestPrepareOpsManagerConnection_TagNamespace(t *testing.T) {
	callPrepare := func(tagNamespace bool) *om.MockedOmConnection {
		ctx := context.Background()
		kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
		controller := NewReconcileCommonController(ctx, kubeClient, nil)
		projectConfig, err := project.ReadProjectConfig(ctx, controller.client, kube.ObjectKey(mock.TestNamespace, mock.TestProjectConfigMapName), "mdb-name")
		require.NoError(t, err)
		credsConfig, err := project.ReadCredentials(ctx, controller.SecretClient, kube.ObjectKey(mock.TestNamespace, mock.TestCredentialsSecretName), &zap.SugaredLogger{})
		require.NoError(t, err)
		conn, _, err := connection.PrepareOpsManagerConnection(ctx, controller.SecretClient, projectConfig, credsConfig, omConnectionFactory.GetConnectionFunc, mock.TestNamespace, tagNamespace, zap.S())
		require.NoError(t, err)
		return conn.(*om.MockedOmConnection)
	}

	t.Run("namespace tag is added when tagNamespace is true", func(t *testing.T) {
		mockOm := callPrepare(true)
		tags := mockOm.FindGroup(om.TestGroupName).Tags
		assert.Contains(t, tags, strings.ToUpper(mock.TestNamespace))
	})

	t.Run("namespace tag is not added and UpdateProject is not called when tagNamespace is false", func(t *testing.T) {
		mockOm := callPrepare(false)
		tags := mockOm.FindGroup(om.TestGroupName).Tags
		assert.NotContains(t, tags, strings.ToUpper(mock.TestNamespace))
		mockOm.CheckOperationsDidntHappen(t, reflect.ValueOf(mockOm.UpdateProject))
	})
}

// TestPrepareOmConnection_FindExistingGroup finds existing group when org ID is specified, no new Project or Organization
// is created
func TestPrepareOmConnection_FindExistingGroup(t *testing.T) {
	ctx := context.Background()
	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	kubeClient := mock.NewEmptyFakeClientWithInterceptor(omConnectionFactory, []client.Object{
		mock.GetProjectConfigMap(mock.TestProjectConfigMapName, om.TestGroupName, om.TestOrgID),
		mock.GetCredentialsSecret(om.TestUser, om.TestApiKey),
	}...)
	omConnectionFactory.SetPostCreateHook(func(c om.Connection) {
		// Important: the organization for the group has a different name ("foo") then group (om.TestGroupName).
		// So it won't work for cases when the group "was created before" by Operator
		c.(*om.MockedOmConnection).OrganizationsWithGroups = map[*om.Organization][]*om.Project{{ID: om.TestOrgID, Name: "foo"}: {{Name: om.TestGroupName, ID: "existing-group-id", OrgID: om.TestOrgID}}}
	})

	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)
	assert.Equal(t, "existing-group-id", mockOm.GroupID())
	// No new group was created
	assert.Len(t, mockOm.OrganizationsWithGroups, 1)

	mockOm.CheckOrderOfOperations(t, reflect.ValueOf(mockOm.ReadOrganization), reflect.ValueOf(mockOm.ReadProjectsInOrganizationByName))
	mockOm.CheckOperationsDidntHappen(t, reflect.ValueOf(mockOm.ReadOrganizations), reflect.ValueOf(mockOm.CreateProject), reflect.ValueOf(mockOm.ReadProjectsInOrganization))
}

// TestPrepareOmConnection_DuplicatedGroups verifies that if there are groups with the same name but in different organization
// then the new group is created
func TestPrepareOmConnection_DuplicatedGroups(t *testing.T) {
	ctx := context.Background()

	omConnectionFactory := om.NewDefaultCachedOMConnectionFactory()
	kubeClient := mock.NewEmptyFakeClientWithInterceptor(omConnectionFactory, []client.Object{
		mock.GetProjectConfigMap(mock.TestProjectConfigMapName, om.TestGroupName, ""),
		mock.GetCredentialsSecret(om.TestUser, om.TestApiKey),
	}...)
	omConnectionFactory.SetPostCreateHook(func(c om.Connection) {
		// Important: the organization for the group has a different name ("foo") then group (om.TestGroupName).
		// So it won't work for cases when the group "was created before" by Operator
		c.(*om.MockedOmConnection).OrganizationsWithGroups = map[*om.Organization][]*om.Project{{ID: om.TestOrgID, Name: "foo"}: {{Name: om.TestGroupName, ID: "existing-group-id", OrgID: om.TestOrgID}}}
	})

	// The only difference from TestPrepareOmConnection_FindExistingGroup above is that the config map contains only project name
	// but no org ID (see newMockedKubeApi())
	controller := NewReconcileCommonController(ctx, kubeClient, nil)

	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)
	assert.Equal(t, om.TestGroupID, mockOm.GroupID())
	mockOm.CheckGroupInOrganization(t, om.TestGroupName, om.TestGroupName)
	// New group and organization will be created in addition to existing ones
	assert.Len(t, mockOm.OrganizationsWithGroups, 2)

	mockOm.CheckOrderOfOperations(t, reflect.ValueOf(mockOm.ReadOrganizationsByName), reflect.ValueOf(mockOm.CreateProject))
	mockOm.CheckOperationsDidntHappen(t, reflect.ValueOf(mockOm.ReadOrganizations),
		reflect.ValueOf(mockOm.ReadProjectsInOrganization), reflect.ValueOf(mockOm.ReadProjectsInOrganizationByName))
}

// TestPrepareOmConnection_CreateGroup checks that if the group doesn't exist in OM - it is created
func TestPrepareOmConnection_CreateGroup(t *testing.T) {
	ctx := context.Background()
	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	omConnectionFactory.SetPostCreateHook(func(c om.Connection) {
		c.(*om.MockedOmConnection).OrganizationsWithGroups = map[*om.Organization][]*om.Project{}
	})

	controller := NewReconcileCommonController(ctx, kubeClient, nil)

	mockOm, vars := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)

	assert.Equal(t, om.TestGroupID, vars.ProjectID)
	assert.Equal(t, om.TestGroupID, mockOm.GroupID())
	mockOm.CheckGroupInOrganization(t, om.TestGroupName, om.TestGroupName)
	assert.Len(t, mockOm.OrganizationsWithGroups, 1)
	assert.Contains(t, mockOm.FindGroup(om.TestGroupName).Tags, strings.ToUpper(mock.TestNamespace))

	mockOm.CheckOrderOfOperations(t, reflect.ValueOf(mockOm.ReadOrganizationsByName), reflect.ValueOf(mockOm.CreateProject))
	mockOm.CheckOperationsDidntHappen(t, reflect.ValueOf(mockOm.ReadProjectsInOrganization))
}

// TestPrepareOmConnection_CreateGroupFixTags fixes tags if they are not set for existing group
func TestPrepareOmConnection_CreateGroupFixTags(t *testing.T) {
	ctx := context.Background()
	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	omConnectionFactory.SetPostCreateHook(func(c om.Connection) {
		c.(*om.MockedOmConnection).OrganizationsWithGroups = map[*om.Organization][]*om.Project{
			{
				ID:   om.TestOrgID,
				Name: om.TestGroupName,
			}: {
				{
					Name:        om.TestGroupName,
					ID:          "123",
					AgentAPIKey: "12345abcd",
					OrgID:       om.TestOrgID,
				},
			},
		}
	})

	controller := NewReconcileCommonController(ctx, kubeClient, nil)

	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)
	assert.Contains(t, mockOm.FindGroup(om.TestGroupName).Tags, strings.ToUpper(mock.TestNamespace))

	mockOm.CheckOrderOfOperations(t, reflect.ValueOf(mockOm.UpdateProject))
}

func readAgentApiKeyForProject(ctx context.Context, client kubernetesClient.Client, namespace, agentKeySecretName string) (string, error) {
	secret, err := client.GetSecret(ctx, kube.ObjectKey(namespace, agentKeySecretName))
	if err != nil {
		return "", err
	}

	key, ok := secret.Data[util.OmAgentApiKey]
	if !ok {
		return "", xerrors.Errorf("Could not find key \"%s\" in secret %s", util.OmAgentApiKey, agentKeySecretName)
	}

	return strings.TrimSuffix(string(key), "\n"), nil
}

// TestPrepareOmConnection_PrepareAgentKeys checks that agent key is generated and put to secret
func TestPrepareOmConnection_PrepareAgentKeys(t *testing.T) {
	ctx := context.Background()
	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)

	prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)
	key, e := readAgentApiKeyForProject(ctx, controller.client, mock.TestNamespace, mdbv1.AgentAPIKeySecretName(om.TestGroupID))

	assert.NoError(t, e)
	// Unfortunately the key read is not equal to om.TestAgentKey - it's just some set of bytes.
	// This is reproduced only in mocked tests - the production is fine (the key is real string)
	// I assume that it's because when setting the secret data we use 'StringData' but read it back as
	// 'Data' which is binary. May be real kubernetes api reads data as string and updates
	assert.NotNil(t, key)
}

// TestUpdateStatus_Patched makes sure that 'ReconcileCommonController.updateStatus()' changes only status for current
// object in Kubernetes and leaves spec unchanged
func TestUpdateStatus_Patched(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()
	kubeClient, _ := mock.NewDefaultFakeClient(rs)
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	reconciledObject := rs.DeepCopy()
	// The current reconciled object "has diverged" from the one in API server
	reconciledObject.Spec.Version = "10.0.0"
	_, err := controller.updateStatus(ctx, reconciledObject, workflow.Pending("Waiting for secret..."), zap.S())
	assert.NoError(t, err)

	// Verifying that the resource in API server still has the correct spec
	currentRs := mdbv1.MongoDB{}
	assert.NoError(t, kubeClient.Get(ctx, rs.ObjectKey(), &currentRs))

	// The spec hasn't changed - only status
	assert.Equal(t, rs.Spec, currentRs.Spec)
	assert.Equal(t, status.PhasePending, currentRs.Status.Phase)
	assert.Equal(t, "Waiting for secret...", currentRs.Status.Message)
}

func TestReadSubjectFromJustCertificate(t *testing.T) {
	ctx := context.Background()
	assertSubjectFromFileSucceeds(ctx, t, "CN=mms-automation-agent,OU=MongoDB Kubernetes Operator,O=mms-automation-agent,L=NY,ST=NY,C=US", "testdata/certificates/just_certificate")
}

func TestReadSubjectFromCertificateThenKey(t *testing.T) {
	ctx := context.Background()
	assertSubjectFromFileSucceeds(ctx, t, "CN=mms-automation-agent,OU=MongoDB Kubernetes Operator,O=mms-automation-agent,L=NY,ST=NY,C=US", "testdata/certificates/certificate_then_key")
}

func TestReadSubjectFromKeyThenCertificate(t *testing.T) {
	ctx := context.Background()
	assertSubjectFromFileSucceeds(ctx, t, "CN=mms-automation-agent,OU=MongoDB Kubernetes Operator,O=mms-automation-agent,L=NY,ST=NY,C=US", "testdata/certificates/key_then_certificate")
}

func TestReadSubjectFromCertInStrictlyRFC2253(t *testing.T) {
	ctx := context.Background()
	assertSubjectFromFileSucceeds(ctx, t, "CN=mms-agent-cert,O=MongoDB-agent,OU=TSE,L=New Delhi,ST=New Delhi,C=IN", "testdata/certificates/cert_rfc2253")
}

func TestReadSubjectNoCertificate(t *testing.T) {
	assertSubjectFromFileFails(t, "testdata/certificates/just_key")
}

func TestFailWhenRoleAndRoleRefsAreConfigured(t *testing.T) {
	ctx := context.Background()
	customRole := mdbv1.MongoDBRole{
		Role:                       "foo",
		AuthenticationRestrictions: []mdbv1.AuthenticationRestriction{},
		Db:                         "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "readWriteAnyDatabase",
		}},
	}
	roleResource := role.DefaultClusterMongoDBRoleBuilder().Build()
	roleRef := mdbv1.MongoDBRoleRef{
		Name: roleResource.Name,
		Kind: util.ClusterMongoDBRoleKind,
	}
	assert.Nil(t, customRole.Privileges)
	rs := mdbv1.NewDefaultReplicaSetBuilder().SetRoles([]mdbv1.MongoDBRole{customRole}).SetRoleRefs([]mdbv1.MongoDBRoleRef{roleRef}).Build()

	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)

	result := controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), nil, zap.S())
	assert.False(t, result.IsOK())
	assert.Equal(t, status.PhaseFailed, result.Phase())

	ac, err := mockOm.ReadAutomationConfig(ctx)
	assert.NoError(t, err)
	roles, ok := ac.Deployment["roles"].([]mdbv1.MongoDBRole)
	assert.False(t, ok)
	assert.Empty(t, roles)
}

// comparableClient wraps a fake client in a pointer type so multicluster.Entry values
// holding it stay comparable: interceptor-based fake clients are uncomparable struct
// values, which would panic RBACGate.EnsureWatches' entry comparison.
type comparableClient struct{ client.Client }

// enableClusterMongoDBRolesForTesting wires a real RBACGate onto the controller whose
// own-cluster provider entry points at a member fake client that allows the gate's
// SelfSubjectAccessReview probes. It returns the member client for seeding
// ClusterMongoDBRole objects.
func enableClusterMongoDBRolesForTesting(ctx context.Context, t *testing.T, controller *ReconcileCommonController) client.Client {
	s, err := v1.SchemeBuilder.Build()
	require.NoError(t, err)
	require.NoError(t, authorizationv1.AddToScheme(s))
	memberClient := &comparableClient{fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if review, ok := obj.(*authorizationv1.SelfSubjectAccessReview); ok {
				review.Status.Allowed = true
				return nil
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()}
	provider := multicluster.NewProvider()
	controller.clusterRolesGate = featuregate.NewRBACGate(ctx, "test-own-cluster", provider, featuregate.RBACRequirement{Group: "mongodb.com", Resource: "clustermongodbroles", Verbs: []string{"get", "list", "watch"}}, zap.S())
	controller.memberClustersProvider = provider
	controller.clusterIdentity = "test-own-cluster"
	provider.Set(ctx, "test-own-cluster", multicluster.Entry{Client: memberClient})
	return memberClient
}

func TestRoleRefsAreAdded(t *testing.T) {
	ctx := context.Background()
	roleResource := role.DefaultClusterMongoDBRoleBuilder().Build()
	roleRefs := []mdbv1.MongoDBRoleRef{
		{
			Name: roleResource.Name,
			Kind: util.ClusterMongoDBRoleKind,
		},
	}
	rs := mdbv1.NewDefaultReplicaSetBuilder().SetRoleRefs(roleRefs).Build()

	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	memberClient := enableClusterMongoDBRolesForTesting(ctx, t, controller)
	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)

	_ = memberClient.Create(ctx, roleResource)

	controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), nil, zap.S())

	ac, err := mockOm.ReadAutomationConfig(ctx)
	assert.NoError(t, err)
	roles, ok := ac.Deployment["roles"].([]mdbv1.MongoDBRole)
	assert.True(t, ok)
	assert.NotNil(t, roles[0].Privileges)
	assert.Len(t, roles, 1)
}

func TestErrorWhenRoleRefIsWrong(t *testing.T) {
	ctx := context.Background()
	roleResource := role.DefaultClusterMongoDBRoleBuilder().Build()
	roleRefs := []mdbv1.MongoDBRoleRef{
		{
			Name: roleResource.Name,
			Kind: "WrongMongoDBRoleReference",
		},
	}
	rs := mdbv1.NewDefaultReplicaSetBuilder().SetRoleRefs(roleRefs).Build()

	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	memberClient := enableClusterMongoDBRolesForTesting(ctx, t, controller)
	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)

	_ = memberClient.Create(ctx, roleResource)

	result := controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), nil, zap.S())
	assert.False(t, result.IsOK())
	assert.Equal(t, status.PhaseFailed, result.Phase())

	ac, err := mockOm.ReadAutomationConfig(ctx)
	assert.NoError(t, err)
	roles, ok := ac.Deployment["roles"].([]mdbv1.MongoDBRole)
	assert.False(t, ok)
	assert.Empty(t, roles)
}

func TestErrorWhenRoleDoesNotExist(t *testing.T) {
	ctx := context.Background()
	roleResource := role.DefaultClusterMongoDBRoleBuilder().Build()
	roleRefs := []mdbv1.MongoDBRoleRef{
		{
			Name: roleResource.Name,
			Kind: util.ClusterMongoDBRoleKind,
		},
	}
	rs := mdbv1.NewDefaultReplicaSetBuilder().SetRoleRefs(roleRefs).Build()

	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	enableClusterMongoDBRolesForTesting(ctx, t, controller)
	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)

	result := controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), nil, zap.S())
	assert.False(t, result.IsOK())
	assert.Equal(t, status.PhaseFailed, result.Phase())

	ac, err := mockOm.ReadAutomationConfig(ctx)
	assert.NoError(t, err)
	roles, ok := ac.Deployment["roles"].([]mdbv1.MongoDBRole)
	assert.False(t, ok)
	assert.Empty(t, roles)
}

func TestErrorWhenRoleRefsConfiguredAndGateDisabled(t *testing.T) {
	ctx := context.Background()
	roleResource := role.DefaultClusterMongoDBRoleBuilder().Build()
	roleRefs := []mdbv1.MongoDBRoleRef{
		{
			Name: roleResource.Name,
			Kind: util.ClusterMongoDBRoleKind,
		},
	}
	rs := mdbv1.NewDefaultReplicaSetBuilder().SetRoleRefs(roleRefs).Build()

	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	controller.clusterRolesGate = featuregate.NewRBACGate(ctx, "", nil, featuregate.RBACRequirement{}, zap.S())
	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)

	_ = kubeClient.Create(ctx, roleResource)

	result := controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), nil, zap.S())
	assert.False(t, result.IsOK())
	assert.Equal(t, status.PhaseFailed, result.Phase())

	_, err := controller.getRoles(ctx, rs.Spec.DbCommonSpec, kube.ObjectKeyFromApiObject(rs))
	require.Error(t, err)
	assert.Equal(t, "spec.security.roleRefs is set, but this operator cannot use ClusterMongoDBRole: no member cluster name is configured", err.Error())
}

// TestRoleRefsRealGateProbe exercises getRoles with a real RBACGate probing a member
// cluster client: the role is resolved when the SSAR allows and the friendly error is
// returned when it denies.
func TestRoleRefsRealGateProbe(t *testing.T) {
	ctx := context.Background()
	roleResource := role.DefaultClusterMongoDBRoleBuilder().Build()
	roleRefs := []mdbv1.MongoDBRoleRef{
		{
			Name: roleResource.Name,
			Kind: util.ClusterMongoDBRoleKind,
		},
	}
	rs := mdbv1.NewDefaultReplicaSetBuilder().SetRoleRefs(roleRefs).Build()

	s, err := v1.SchemeBuilder.Build()
	require.NoError(t, err)
	require.NoError(t, authorizationv1.AddToScheme(s))

	var allowed atomic.Bool
	memberClient := &comparableClient{fake.NewClientBuilder().WithScheme(s).WithObjects(roleResource).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			review, ok := obj.(*authorizationv1.SelfSubjectAccessReview)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			review.Status.Allowed = allowed.Load()
			return nil
		},
	}).Build()}

	kubeClient, _ := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	provider := multicluster.NewProvider()
	controller.clusterRolesGate = featuregate.NewRBACGate(ctx, "test-own-cluster", provider, featuregate.RBACRequirement{Group: "mongodb.com", Resource: "clustermongodbroles", Verbs: []string{"get", "list", "watch"}}, zap.S())
	controller.memberClustersProvider = provider
	controller.clusterIdentity = "test-own-cluster"
	provider.Set(ctx, "test-own-cluster", multicluster.Entry{Cluster: multicluster.New(memberClient), Client: memberClient, ResourceName: "own-cluster"})

	allowed.Store(true)
	roles, err := controller.getRoles(ctx, rs.Spec.DbCommonSpec, kube.ObjectKeyFromApiObject(rs))
	require.NoError(t, err)
	require.Len(t, roles, 1)
	assert.Equal(t, roleResource.Spec.Role, roles[0].Role)

	allowed.Store(false)
	_, err = controller.getRoles(ctx, rs.Spec.DbCommonSpec, kube.ObjectKeyFromApiObject(rs))
	require.Error(t, err)
	assert.Equal(t, `spec.security.roleRefs is set, but this operator cannot use ClusterMongoDBRole: the ServiceAccount on member cluster "test-own-cluster" is not allowed to get clustermongodbroles.mongodb.com`, err.Error())
}

func TestGetRoleRefsForbidden(t *testing.T) {
	ctx := context.Background()
	roleResource := role.DefaultClusterMongoDBRoleBuilder().Build()
	roleRefs := []mdbv1.MongoDBRoleRef{{Name: roleResource.Name, Kind: util.ClusterMongoDBRoleKind}}

	s, err := v1.SchemeBuilder.Build()
	require.NoError(t, err)
	roleClient := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return apiErrors.NewForbidden(schema.GroupResource{Group: "mongodb.com", Resource: "clustermongodbroles"}, key.Name, xerrors.New("RBAC denied"))
		},
	}).Build()

	kubeClient, _ := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	rs := mdbv1.NewDefaultReplicaSetBuilder().SetRoleRefs(roleRefs).Build()

	_, err = controller.getRoleRefs(ctx, roleClient, roleRefs, kube.ObjectKeyFromApiObject(rs), rs.Spec.Version)
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "spec.security.roleRefs is set, but this operator cannot use ClusterMongoDBRole: access to ClusterMongoDBRole 'default-role' was denied: "), err.Error())
	assert.Contains(t, err.Error(), "RBAC denied")
}

func TestEnsureRolesErrors(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name           string
		referencedRole *role.ClusterMongoDBRole
		expectedError  string
	}{
		{
			name:           "referenced role with an empty name",
			referencedRole: clusterMongoDBRoleWith(mdbv1.MongoDBRole{Db: "admin"}),
			expectedError:  "Error validating role 'default-role' - Cannot create a role with an empty name",
		},
		{
			name: "referenced role with an invalid action",
			referencedRole: clusterMongoDBRoleWith(mdbv1.MongoDBRole{
				Role:       "invalid-action",
				Db:         "admin",
				Privileges: []mdbv1.Privilege{{Actions: []string{"insertFoo"}, Resource: mdbv1.Resource{Db: new("admin"), Collection: new("foo")}}},
			}),
			expectedError: "Error validating role 'default-role' - Privilege is invalid - Actions are not valid - insertFoo is not a valid db action",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
			controller := NewReconcileCommonController(ctx, kubeClient, nil)
			memberClient := enableClusterMongoDBRolesForTesting(ctx, t, controller)
			mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)

			require.NoError(t, memberClient.Create(ctx, tt.referencedRole))
			rs := mdbv1.NewDefaultReplicaSetBuilder().
				SetRoleRefs([]mdbv1.MongoDBRoleRef{{Name: tt.referencedRole.Name, Kind: util.ClusterMongoDBRoleKind}}).
				Build()

			result := controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), nil, zap.S())
			require.Equal(t, status.PhaseFailed, result.Phase())
			require.Equal(t, tt.expectedError, statusMsg(result))
		})
	}
}

func clusterMongoDBRoleWith(spec mdbv1.MongoDBRole) *role.ClusterMongoDBRole {
	roleResource := role.DefaultClusterMongoDBRoleBuilder().Build()
	roleResource.Spec.MongoDBRole = spec
	return roleResource
}

func TestDontSendNilPrivileges(t *testing.T) {
	ctx := context.Background()
	customRole := mdbv1.MongoDBRole{
		Role:                       "foo",
		AuthenticationRestrictions: []mdbv1.AuthenticationRestriction{},
		Db:                         "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "readWriteAnyDatabase",
		}},
	}
	assert.Nil(t, customRole.Privileges)
	rs := DefaultReplicaSetBuilder().SetRoles([]mdbv1.MongoDBRole{customRole}).Build()
	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)
	controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), nil, zap.S())
	ac, err := mockOm.ReadAutomationConfig(ctx)
	assert.NoError(t, err)
	roles, ok := ac.Deployment["roles"].([]mdbv1.MongoDBRole)
	assert.True(t, ok)
	assert.NotNil(t, roles[0].Privileges)
}

func TestCheckEmptyStringsInPrivilegesEquivalentToNotPassingFields(t *testing.T) {
	ctx := context.Background()

	roleWithEmptyStrings := mdbv1.MongoDBRole{
		Role: "withEmptyStrings",
		Db:   "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "read",
		}},
		Privileges: []mdbv1.Privilege{
			{
				Resource: mdbv1.Resource{
					Db:         new("config"),
					Collection: new(""), // Explicit empty string
				},
				Actions: []string{"find", "update", "insert", "remove"},
			},
			{
				Resource: mdbv1.Resource{
					Db:         new("users"),
					Collection: new("usersCollection"),
				},
				Actions: []string{"update", "insert", "remove"},
			},
			{
				Resource: mdbv1.Resource{
					Db:         new(""), // Explicit empty string
					Collection: new(""), // Explicit empty string
				},
				Actions: []string{"find"},
			},
			{
				Resource: mdbv1.Resource{
					Cluster: new(true),
				},
				Actions: []string{"find"},
			},
			{
				Resource: mdbv1.Resource{
					Cluster:    new(true),
					Db:         new(""),
					Collection: new(""),
				},
				Actions: []string{"find"},
			},
		},
	}

	// Role without empty strings (fields omitted, which should result in empty strings for string types)
	roleWithoutEmptyStrings := mdbv1.MongoDBRole{
		Role: "withoutEmptyFields",
		Db:   "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "read",
		}},
		Privileges: []mdbv1.Privilege{
			{
				Resource: mdbv1.Resource{
					Db: new("config"),
					// field not set, should pass ""
				},
				Actions: []string{"find", "update", "insert", "remove"},
			},
			{
				Resource: mdbv1.Resource{
					Db:         new("users"),
					Collection: new("usersCollection"),
				},
				Actions: []string{"update", "insert", "remove"},
			},
			{
				Resource: mdbv1.Resource{
					// fields not set, should be passed as empty strings
				},
				Actions: []string{"find"},
			},
			{
				Resource: mdbv1.Resource{
					Cluster: new(true),
				},
				Actions: []string{"find"},
			},
		},
	}

	rs := DefaultReplicaSetBuilder().SetRoles([]mdbv1.MongoDBRole{roleWithEmptyStrings, roleWithoutEmptyStrings}).Build()
	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)

	controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), nil, zap.S())

	ac, err := mockOm.ReadAutomationConfig(ctx)
	assert.NoError(t, err)
	roles, ok := ac.Deployment["roles"].([]mdbv1.MongoDBRole)
	assert.True(t, ok)
	require.Len(t, roles, 2)

	// we iterate over two created privileges because both should end with the same result
	for i := range 2 {
		assert.Nil(t, roles[i].Privileges[0].Resource.Cluster)
		assert.Equal(t, new("config"), roles[i].Privileges[0].Resource.Db)
		// even if the db or collection field is not passed it must result in empty string
		assert.Equal(t, new(""), roles[i].Privileges[0].Resource.Collection)

		assert.Nil(t, roles[i].Privileges[1].Resource.Cluster)
		assert.Equal(t, new("users"), roles[i].Privileges[1].Resource.Db)
		assert.Equal(t, new("usersCollection"), roles[i].Privileges[1].Resource.Collection)

		assert.Nil(t, roles[i].Privileges[2].Resource.Cluster)
		assert.Equal(t, new(""), roles[i].Privileges[2].Resource.Db)
		assert.Equal(t, new(""), roles[i].Privileges[2].Resource.Collection)

		require.NotNil(t, roles[i].Privileges[3].Resource.Cluster)
		assert.True(t, *roles[i].Privileges[3].Resource.Cluster)
		assert.Nil(t, roles[i].Privileges[3].Resource.Db)
		assert.Nil(t, roles[i].Privileges[3].Resource.Collection)
	}
}

func TestMergeRoles(t *testing.T) {
	externalRole := mdbv1.MongoDBRole{
		Role: "ext_role",
		Db:   "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "read",
		}},
	}
	role1 := mdbv1.MongoDBRole{
		Role: "role1",
		Db:   "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "readWrite",
		}},
	}

	role2 := mdbv1.MongoDBRole{
		Role: "role2",
		Db:   "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "readWrite",
		}},
	}

	tests := []struct {
		name          string
		deployedRoles []mdbv1.MongoDBRole
		currentRoles  []mdbv1.MongoDBRole
		previousRoles []string
		expectedRoles []mdbv1.MongoDBRole
	}{
		// externalRole was added via UI
		// role1 and role2 were defined in the CR
		// role2 was removed from the CR
		{
			name:          "Removing role from resource",
			deployedRoles: []mdbv1.MongoDBRole{externalRole, role1, role2},
			currentRoles:  []mdbv1.MongoDBRole{role1},
			previousRoles: []string{"role1@admin", "role2@admin"},
			expectedRoles: []mdbv1.MongoDBRole{externalRole, role1},
		},
		// externalRole was added via UI
		// role1 was defined in the CR
		// role2 was added in the CR
		{
			name:          "Adding role in resource",
			deployedRoles: []mdbv1.MongoDBRole{externalRole, role1},
			currentRoles:  []mdbv1.MongoDBRole{role1, role2},
			previousRoles: []string{"role1@admin"},
			expectedRoles: []mdbv1.MongoDBRole{externalRole, role1, role2},
		},
		{
			name:          "Idempotency",
			deployedRoles: []mdbv1.MongoDBRole{externalRole, role1, role2},
			currentRoles:  []mdbv1.MongoDBRole{role1, role2},
			previousRoles: []string{"role1@admin", "role2@admin"},
			expectedRoles: []mdbv1.MongoDBRole{externalRole, role1, role2},
		},
		{
			name:          "Nil previous roles - adding all defined roles",
			deployedRoles: []mdbv1.MongoDBRole{externalRole, role1, role2},
			currentRoles:  []mdbv1.MongoDBRole{role1, role2},
			previousRoles: nil,
			expectedRoles: []mdbv1.MongoDBRole{externalRole, role1, role2},
		},
		{
			name:          "Nil current roles - removing all defined roles",
			deployedRoles: []mdbv1.MongoDBRole{externalRole, role1, role2},
			currentRoles:  nil,
			previousRoles: []string{"role1@admin", "role2@admin"},
			expectedRoles: []mdbv1.MongoDBRole{externalRole},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mergedRoles := mergeRoles(tc.deployedRoles, tc.currentRoles, tc.previousRoles)

			require.Len(t, mergedRoles, len(tc.expectedRoles))
			for _, r := range tc.expectedRoles {
				assert.Contains(t, mergedRoles, r)
			}
		})
	}
}

func TestExternalRoleIsNotRemoved(t *testing.T) {
	ctx := context.Background()

	role := mdbv1.MongoDBRole{
		Role: "embedded-role",
		Db:   "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "read",
		}},
	}

	rs := DefaultReplicaSetBuilder().SetRoles([]mdbv1.MongoDBRole{role}).Build()
	kubeClient, omConnectionFactory := mock.NewDefaultFakeClient()
	controller := NewReconcileCommonController(ctx, kubeClient, nil)
	mockOm, _ := prepareConnection(ctx, controller, omConnectionFactory.GetConnectionFunc, t)

	// Create deployment with one embedded role
	controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), nil, zap.S())

	roles := mockOm.GetRoles()
	require.Len(t, roles, 1)

	// Add external role directly to OM (via UI/API)
	externalRole := mdbv1.MongoDBRole{
		Role: "external-role",
		Db:   "admin",
		Roles: []mdbv1.InheritedRole{{
			Db:   "admin",
			Role: "read",
		}},
	}
	mockOm.AddRole(externalRole)

	// Ensure external role is added
	roles = mockOm.GetRoles()
	require.Len(t, roles, 2)

	// Reconcile again - role created from the UI should still be there
	roleStrings, _ := controller.getRoleStrings(ctx, rs.Spec.DbCommonSpec, kube.ObjectKeyFromApiObject(rs))
	controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), roleStrings, zap.S())

	roles = mockOm.GetRoles()
	require.Len(t, roles, 2)

	// Delete embedded role, only the external should remain
	rs.Spec.Security.Roles = nil
	controller.ensureRoles(ctx, rs.Spec.DbCommonSpec, mockOm, kube.ObjectKeyFromApiObject(rs), roleStrings, zap.S())

	roles = mockOm.GetRoles()
	require.Len(t, roles, 1)
	assert.Equal(t, roles[0].Role, "external-role")
}

// TestSetupCommonWatchers_NilTLSConfig_WithCertificatesSecretsPrefix tests that SetupCommonWatchers
// handles the case when CertificatesSecretsPrefix is set but TLSConfig is nil.
// This tests the fix for CLOUDP-352133: IsTLSEnabled() returns true when
// CertificatesSecretsPrefix is set, and the code must handle nil TLSConfig gracefully.
func TestSetupCommonWatchers_NilTLSConfig_WithCertificatesSecretsPrefix(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()
	// Set CertificatesSecretsPrefix but leave TLSConfig nil
	// IsTLSEnabled() will return true because CertificatesSecretsPrefix != ""
	// The code should handle nil TLSConfig gracefully without panicking
	rs.Spec.Security = &mdbv1.Security{
		CertificatesSecretsPrefix: "my-prefix",
		// TLSConfig is intentionally nil
	}

	kubeClient, _ := mock.NewDefaultFakeClient(rs)
	controller := NewReconcileCommonController(ctx, kubeClient, nil)

	assert.NotPanics(t, func() {
		controller.SetupCommonWatchers(rs, nil, nil, rs.Name)
	}, "SetupCommonWatchers should not panic when CertificatesSecretsPrefix is set but TLSConfig is nil")
}

func TestSecretWatcherWithAllResources(t *testing.T) {
	ctx := context.Background()
	caName := "custom-ca"
	rs := DefaultReplicaSetBuilder().EnableTLS().EnableX509().SetTLSCA(caName).Build()
	rs.Spec.Security.Authentication.InternalCluster = "X509"
	kubeClient, _ := mock.NewDefaultFakeClient(rs)
	controller := NewReconcileCommonController(ctx, kubeClient, nil)

	controller.SetupCommonWatchers(rs, nil, nil, rs.Name)

	// TODO: unify the watcher setup with the secret creation/mounting code in database creation
	memberCert := rs.GetSecurity().MemberCertificateSecretName(rs.Name)
	internalAuthCert := rs.GetSecurity().InternalClusterAuthSecretName(rs.Name)
	agentCert := rs.GetSecurity().AgentClientCertificateSecretName(rs.Name)

	expected := map[watch.Object][]types.NamespacedName{
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, mock.TestProjectConfigMapName)}: {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, caName)}:                        {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, rs.Spec.Credentials)}:              {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, memberCert)}:                       {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, internalAuthCert)}:                 {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, agentCert)}:                        {kube.ObjectKey(mock.TestNamespace, rs.Name)},
	}

	assert.Equal(t, expected, controller.resourceWatcher.GetWatchedResources())
}

func TestSecretWatcherWithSelfProvidedTLSSecretNames(t *testing.T) {
	ctx := context.Background()
	caName := "custom-ca"

	rs := DefaultReplicaSetBuilder().EnableTLS().EnableX509().SetTLSCA(caName).Build()
	kubeClient, _ := mock.NewDefaultFakeClient(rs)
	controller := NewReconcileCommonController(ctx, kubeClient, nil)

	controller.SetupCommonWatchers(rs, func() []string {
		return []string{"a-secret"}
	}, nil, rs.Name)

	expected := map[watch.Object][]types.NamespacedName{
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, mock.TestProjectConfigMapName)}: {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, caName)}:                        {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, rs.Spec.Credentials)}:              {kube.ObjectKey(mock.TestNamespace, rs.Name)},
		{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, "a-secret")}:                       {kube.ObjectKey(mock.TestNamespace, rs.Name)},
	}

	assert.Equal(t, expected, controller.resourceWatcher.GetWatchedResources())
}

func TestSetupCommonWatchers_ManagedCertificateCARefs(t *testing.T) {
	ctx := context.Background()
	ref := func(name, kind string) mdbv1.CARef {
		return mdbv1.CARef{Name: name, Kind: kind, Key: "ca.crt"}
	}
	refPtr := func(r mdbv1.CARef) *mdbv1.CARef { return &r }

	tests := []struct {
		name        string
		managedCert *mdbv1.ManagedCertificate
		expectedCA  []watch.Object
	}{
		{
			name:        "no managedCertificate",
			managedCert: nil,
		},
		{
			name:        "no CA sources",
			managedCert: &mdbv1.ManagedCertificate{Server: &mdbv1.CertificateConfig{}, Client: &mdbv1.CertificateConfig{}},
		},
		{
			name: "server ca and additionalTrustedCAs",
			managedCert: &mdbv1.ManagedCertificate{Server: &mdbv1.CertificateConfig{
				CA:                   refPtr(ref("server-ca", "ConfigMap")),
				AdditionalTrustedCAs: []mdbv1.CARef{ref("server-extra-cm", "ConfigMap"), ref("server-extra-secret", "Secret")},
			}},
			expectedCA: []watch.Object{
				{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, "server-ca")},
				{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, "server-extra-cm")},
				{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, "server-extra-secret")},
			},
		},
		{
			name: "client ca and additionalTrustedCAs",
			managedCert: &mdbv1.ManagedCertificate{Client: &mdbv1.CertificateConfig{
				CA:                   refPtr(ref("client-ca", "Secret")),
				AdditionalTrustedCAs: []mdbv1.CARef{ref("client-extra-cm", "ConfigMap")},
			}},
			expectedCA: []watch.Object{
				{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, "client-ca")},
				{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, "client-extra-cm")},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rs := DefaultReplicaSetBuilder().Build()
			rs.Spec.Security = &mdbv1.Security{ManagedCertificate: tc.managedCert}
			kubeClient, _ := mock.NewDefaultFakeClient(rs)
			controller := NewReconcileCommonController(ctx, kubeClient, nil)

			controller.SetupCommonWatchers(rs, nil, nil, rs.Name)

			dependent := kube.ObjectKey(mock.TestNamespace, rs.Name)
			expected := map[watch.Object][]types.NamespacedName{
				{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, mock.TestProjectConfigMapName)}: {dependent},
				{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, rs.Spec.Credentials)}:              {dependent},
			}
			if tc.managedCert != nil {
				memberCert := rs.GetSecurity().MemberCertificateSecretName(rs.Name)
				expected[watch.Object{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, memberCert)}] = []types.NamespacedName{dependent}
			}
			for _, watched := range tc.expectedCA {
				expected[watched] = []types.NamespacedName{dependent}
			}

			assert.Equal(t, expected, controller.resourceWatcher.GetWatchedResources())
		})
	}
}

func TestSecretWatcherWithManagedCertificateCARefs(t *testing.T) {
	ctx := context.Background()
	rs := DefaultReplicaSetBuilder().Build()
	rs.Spec.Security = &mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{
		Server: &mdbv1.CertificateConfig{
			IssuerRef:            &mdbv1.IssuerRef{Name: "my-issuer"},
			CA:                   &mdbv1.CARef{Name: "server-ca", Kind: "ConfigMap", Key: "ca.crt"},
			AdditionalTrustedCAs: []mdbv1.CARef{{Name: "server-extra", Kind: "Secret", Key: "tls.crt"}},
		},
		Client: &mdbv1.CertificateConfig{
			AdditionalTrustedCAs: []mdbv1.CARef{{Name: "client-extra", Kind: "ConfigMap", Key: "ca.crt"}},
		},
	}}
	kubeClient, _ := mock.NewDefaultFakeClient(rs)
	controller := NewReconcileCommonController(ctx, kubeClient, nil)

	controller.SetupCommonWatchers(rs, nil, nil, rs.Name)

	watched := controller.resourceWatcher.GetWatchedResources()
	dependent := []types.NamespacedName{kube.ObjectKey(mock.TestNamespace, rs.Name)}
	assert.Equal(t, dependent, watched[watch.Object{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, "server-ca")}])
	assert.Equal(t, dependent, watched[watch.Object{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, "server-extra")}])
	assert.Equal(t, dependent, watched[watch.Object{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, "client-extra")}])
	// a CA of a Secret kind is not watched as a ConfigMap, and the other way around
	assert.NotContains(t, watched, watch.Object{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, "server-ca")})
	assert.NotContains(t, watched, watch.Object{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, "server-extra")})

	// the sources are no longer watched once they are removed from the spec
	rs.Spec.Security.ManagedCertificate = &mdbv1.ManagedCertificate{}
	controller.SetupCommonWatchers(rs, nil, nil, rs.Name)
	watched = controller.resourceWatcher.GetWatchedResources()
	assert.NotContains(t, watched, watch.Object{ResourceType: watch.ConfigMap, Resource: kube.ObjectKey(mock.TestNamespace, "server-ca")})
	assert.NotContains(t, watched, watch.Object{ResourceType: watch.Secret, Resource: kube.ObjectKey(mock.TestNamespace, "server-extra")})
}

func TestAgentCertHashAndPath(t *testing.T) {
	ctx := context.Background()
	kubeClient, _ := mock.NewDefaultFakeClient(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tls-secret",
				Namespace: mock.TestNamespace,
			},
			StringData: map[string]string{
				corev1.TLSCertKey: "fake-contents",
			},
			Type: corev1.SecretTypeTLS,
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "opaque-secret",
				Namespace: mock.TestNamespace,
			},
			StringData: map[string]string{
				corev1.TLSCertKey: "fake-contents",
			},
			Type: corev1.SecretTypeOpaque,
		},
	)
	controller := NewReconcileCommonController(ctx, kubeClient, nil)

	tests := []struct {
		name         string
		secretName   string
		expectedHash string
		expectedPath string
	}{
		{
			name:         "TLS secret",
			secretName:   "tls-secret",
			expectedHash: "IQJW7I2VWNTYUEKGVULPP2DET2KPWT6CD7TX5AYQYBQPMHFK76FA",
			expectedPath: "/mongodb-automation/agent-certs/IQJW7I2VWNTYUEKGVULPP2DET2KPWT6CD7TX5AYQYBQPMHFK76FA",
		},
		{
			name:         "Opaque secret",
			secretName:   "opaque-secret",
			expectedHash: "",
			expectedPath: "",
		},
		{
			name:         "Secret doesn't exist",
			secretName:   "non-existent-secret",
			expectedHash: "",
			expectedPath: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hash, path := controller.agentCertHashAndPath(ctx, zap.S(), mock.TestNamespace, tc.secretName, "")
			assert.Equal(t, tc.expectedHash, hash)
			assert.Equal(t, tc.expectedPath, path)
		})
	}
}

func assertSubjectFromFileFails(t *testing.T, filePath string) {
	assertSubjectFromFile(t, "", filePath, false)
}

func assertSubjectFromFileSucceeds(ctx context.Context, t *testing.T, expectedSubject, filePath string) {
	assertSubjectFromFile(t, expectedSubject, filePath, true)
}

func assertSubjectFromFile(t *testing.T, expectedSubject, filePath string, passes bool) {
	data, err := os.ReadFile(filePath)
	assert.NoError(t, err)
	subject, err := getSubjectFromCertificate(string(data))
	if passes {
		assert.NoError(t, err)
	} else {
		assert.Error(t, err)
	}
	assert.Equal(t, expectedSubject, subject)
}

func prepareConnection(ctx context.Context, controller *ReconcileCommonController, omConnectionFunc om.ConnectionFactory, t *testing.T) (*om.MockedOmConnection, *env.PodEnvVars) {
	projectConfig, err := project.ReadProjectConfig(ctx, controller.client, kube.ObjectKey(mock.TestNamespace, mock.TestProjectConfigMapName), "mdb-name")
	assert.NoError(t, err)
	credsConfig, err := project.ReadCredentials(ctx, controller.SecretClient, kube.ObjectKey(mock.TestNamespace, mock.TestCredentialsSecretName), &zap.SugaredLogger{})
	assert.NoError(t, err)

	conn, _, e := connection.PrepareOpsManagerConnection(ctx, controller.SecretClient, projectConfig, credsConfig, omConnectionFunc, mock.TestNamespace, true, zap.S())
	mockOm := conn.(*om.MockedOmConnection)
	assert.NoError(t, e)
	return mockOm, newPodVars(conn, projectConfig, mdbv1.Warn)
}

func requestFromObject(object metav1.Object) reconcile.Request {
	return reconcile.Request{NamespacedName: mock.ObjectKeyFromApiObject(object)}
}

func testConnectionSpec() mdbv1.ConnectionSpec {
	return mdbv1.ConnectionSpec{
		SharedConnectionSpec: mdbv1.SharedConnectionSpec{
			OpsManagerConfig: &mdbv1.PrivateCloudConfig{
				ConfigMapRef: mdbv1.ConfigMapRef{
					Name: mock.TestProjectConfigMapName,
				},
			},
		},
		Credentials: mock.TestCredentialsSecretName,
	}
}

func checkReconcileSuccessful(ctx context.Context, t *testing.T, reconciler reconcile.Reconciler, object *mdbv1.MongoDB, client client.Client) {
	err := client.Update(ctx, object)
	require.NoError(t, err)

	result, err := reconciler.Reconcile(ctx, requestFromObject(object))
	require.NoError(t, err)
	require.Equal(t, reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}, result)

	// also need to make sure the object status is updated to successful
	assert.NoError(t, client.Get(ctx, mock.ObjectKeyFromApiObject(object), object))
	assert.Equal(t, status.PhaseRunning, object.Status.Phase)

	expectedLink := deployment.Link(om.TestURL, om.TestGroupID)

	// fields common to all resource types
	assert.Equal(t, object.Spec.Version, object.Status.Version)
	assert.Equal(t, expectedLink, object.Status.Link)
	assert.Equal(t, om.TestGroupID, object.Status.ProjectId)
	assert.NotNil(t, object.Status.LastTransition)
	assert.NotEqual(t, object.Status.LastTransition, "")

	assert.Equal(t, object.GetGeneration(), object.Status.ObservedGeneration)

	switch object.Spec.ResourceType {
	case mdbv1.ReplicaSet:
		assert.Equal(t, object.Spec.Members, object.Status.Members)
	case mdbv1.ShardedCluster:
		if object.Spec.IsMultiCluster() {
			assert.Equal(t, object.Spec.ShardCount, object.Status.ShardCount)
		} else {
			assert.Equal(t, object.Spec.ConfigServerCount, object.Status.ConfigServerCount)
			assert.Equal(t, object.Spec.MongosCount, object.Status.MongosCount)
			assert.Equal(t, object.Spec.MongodsPerShardCount, object.Status.MongodsPerShardCount)
			assert.Equal(t, object.Spec.ShardCount, object.Status.ShardCount)
		}
	}
	require.NoError(t, client.Get(ctx, kube.ObjectKeyFromApiObject(object), object))
}

func checkOMReconciliationSuccessful(ctx context.Context, t *testing.T, reconciler reconcile.Reconciler, om *omv1.MongoDBOpsManager, client client.Client) {
	res, err := reconciler.Reconcile(ctx, requestFromObject(om))
	expected, _ := workflow.Pending("doesn't matter").Requeue().ReconcileResult()
	assert.Equal(t, expected, res)
	assert.NoError(t, err)

	res, err = reconciler.Reconcile(ctx, requestFromObject(om))
	expected = reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}
	assert.Equal(t, expected, res)
	assert.NoError(t, err)

	require.NoError(t, client.Get(ctx, kube.ObjectKeyFromApiObject(om), om))
}

func checkOMReconciliationInvalid(ctx context.Context, t *testing.T, reconciler reconcile.Reconciler, om *omv1.MongoDBOpsManager, client client.Client) {
	res, err := reconciler.Reconcile(ctx, requestFromObject(om))
	expected, _ := workflow.Pending("doesn't matter").Requeue().ReconcileResult()
	assert.Equal(t, expected, res)
	assert.NoError(t, err)

	res, err = reconciler.Reconcile(ctx, requestFromObject(om))
	expected, _ = workflow.Invalid("doesn't matter").ReconcileResult()
	assert.Equal(t, expected, res)
	assert.NoError(t, err)

	require.NoError(t, client.Get(ctx, kube.ObjectKeyFromApiObject(om), om))
}

func checkOMReconciliationPending(ctx context.Context, t *testing.T, reconciler reconcile.Reconciler, om *omv1.MongoDBOpsManager) {
	res, err := reconciler.Reconcile(ctx, requestFromObject(om))
	assert.NoError(t, err)
	assert.True(t, res.RequeueAfter > 0)
}

func checkReconcileFailed(ctx context.Context, t *testing.T, reconciler reconcile.Reconciler, object *mdbv1.MongoDB, expectedRetry bool, expectedErrorMessage string, client client.Client) {
	failedResult := reconcile.Result{}
	if expectedRetry {
		failedResult.RequeueAfter = 10 * time.Second
	}
	result, e := reconciler.Reconcile(ctx, requestFromObject(object))
	assert.Nil(t, e, "When retrying, error should be nil")
	assert.Equal(t, failedResult, result)

	// also need to make sure the object status is updated to failed
	assert.NoError(t, client.Get(ctx, mock.ObjectKeyFromApiObject(object), object))
	assert.Equal(t, status.PhaseFailed, object.Status.Phase)
	assert.Contains(t, object.Status.Message, expectedErrorMessage)
}

func checkReconcilePending(ctx context.Context, t *testing.T, reconciler reconcile.Reconciler, object *mdbv1.MongoDB, expectedErrorMessage string, client client.Client, requeueAfter time.Duration) {
	failedResult := reconcile.Result{RequeueAfter: requeueAfter * time.Second}
	result, e := reconciler.Reconcile(ctx, requestFromObject(object))
	assert.Nil(t, e, "When pending, error should be nil")
	assert.Equal(t, failedResult, result)

	// also need to make sure the object status is pending
	assert.NoError(t, client.Get(ctx, mock.ObjectKeyFromApiObject(object), object))
	assert.Equal(t, status.PhasePending, object.Status.Phase)
	assert.Contains(t, object.Status.Message, expectedErrorMessage)
}

func getWatch(namespace string, resourceName string, t watch.Type) watch.Object {
	configSecret := watch.Object{
		ResourceType: t,
		Resource: types.NamespacedName{
			Namespace: namespace,
			Name:      resourceName,
		},
	}
	return configSecret
}

type testReconciliationResources struct {
	Resource          *mdbv1.MongoDB
	ReconcilerFactory func(rs *mdbv1.MongoDB, arch architectures.DefaultArchitecture) (reconcile.Reconciler, kubernetesClient.Client)
}

// agentVersionMappingTest is a helper function to verify that the version mapping mechanism works correctly in controllers
// in case retrieving the version fails, the user should have the possibility to override the image in the pod specs
func agentVersionMappingTest(ctx context.Context, t *testing.T, defaultResource testReconciliationResources, overridenResource testReconciliationResources) {
	nonExistingPath := "/foo/bar/foo"

	t.Run("Static architecture, version retrieving fails, image is overriden, reconciliation should succeed", func(t *testing.T) {
		t.Setenv(agentVersionManagement.MappingFilePathEnv, nonExistingPath)
		overridenReconciler, overridenClient := overridenResource.ReconcilerFactory(overridenResource.Resource, architectures.Static)
		checkReconcileSuccessful(ctx, t, overridenReconciler, overridenResource.Resource, overridenClient)
	})

	t.Run("Static architecture, version retrieving fails, image is not overriden, reconciliation should fail", func(t *testing.T) {
		t.Setenv(agentVersionManagement.MappingFilePathEnv, nonExistingPath)
		defaultReconciler, defaultClient := defaultResource.ReconcilerFactory(defaultResource.Resource, architectures.Static)
		checkReconcileFailed(ctx, t, defaultReconciler, defaultResource.Resource, true, "", defaultClient)
	})

	t.Run("Static architecture, version retrieving succeeds, image is not overriden, reconciliation should succeed", func(t *testing.T) {
		defaultReconciler, defaultClient := defaultResource.ReconcilerFactory(defaultResource.Resource, architectures.Static)
		checkReconcileSuccessful(ctx, t, defaultReconciler, defaultResource.Resource, defaultClient)
	})

	t.Run("Non-Static architecture, version retrieving fails, image is not overriden, reconciliation should succeed", func(t *testing.T) {
		t.Setenv(agentVersionManagement.MappingFilePathEnv, nonExistingPath)
		defaultReconciler, defaultClient := defaultResource.ReconcilerFactory(defaultResource.Resource, architectures.NonStatic)
		checkReconcileSuccessful(ctx, t, defaultReconciler, defaultResource.Resource, defaultClient)
	})
}

func testConcurrentReconciles(ctx context.Context, t *testing.T, client client.Client, reconciler reconcile.Reconciler, objects ...client.Object) {
	for _, object := range objects {
		err := mock.CreateOrUpdate(ctx, client, object)
		require.NoError(t, err)
	}

	// Let's have one reconcile first, such that we have the same object reconciles multiple times
	_, err := reconciler.Reconcile(ctx, requestFromObject(objects[0]))
	require.NoError(t, err)
	require.NoError(t, client.Get(ctx, kube.ObjectKeyFromApiObject(objects[0]), objects[0]))

	var wg sync.WaitGroup
	for _, object := range objects {
		wg.Go(func() {
			result, err := reconciler.Reconcile(ctx, requestFromObject(object))
			assert.NoError(t, err)

			// Reconcile again if it's OpsManager, it has to configure AppDB in second run
			if _, ok := object.(*omv1.MongoDBOpsManager); ok {
				result, err = reconciler.Reconcile(ctx, requestFromObject(object))
				assert.NoError(t, err)
			}
			assert.Equal(t, reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}, result)

			// Idempotent reconcile that does not mutate anything, but makes sure we have better code coverage
			result, err = reconciler.Reconcile(ctx, requestFromObject(object))
			assert.NoError(t, err)
			assert.Equal(t, reconcile.Result{RequeueAfter: util.TWENTY_FOUR_HOURS}, result)
		})
	}
	wg.Wait()
}

func testFCVsCases(t *testing.T, verifyFCV func(version string, expectedFCV string, fcvOverride *string, t *testing.T)) {
	// Define the test cases in order. They need to be in order!
	testCases := []struct {
		version     string
		expectedFCV string
		fcvOverride *string
	}{
		{"4.0.0", "4.0", nil},
		{"5.0.0", "4.0", nil},
		{"5.0.0", "4.0", nil},
		{"6.0.0", "6.0", nil},
		{"7.0.0", "7.0", new("AlwaysMatchVersion")},
		{"8.0.0", "8.0", nil},
		{"7.0.0", "7.0", nil},
	}

	// Iterate through the test cases in order
	for _, tc := range testCases {
		t.Run(fmt.Sprintf("Version=%s", tc.version), func(t *testing.T) {
			verifyFCV(tc.version, tc.expectedFCV, tc.fcvOverride, t)
		})
	}
}

func TestAgentVersionFromURL(t *testing.T) {
	testCases := []struct {
		name     string
		url      string
		expected string
	}{
		{
			name:     "rhel8 x86_64",
			url:      "https://mciuploads.s3.amazonaws.com/mms-automation/mongodb-mms-build-agent/builds/patches/6a5f74111e6a450007f4f7a5/automation-agent/local/mongodb-mms-automation-agent-108.0.26.9047-1.rhel8_x86_64.tar.gz",
			expected: "108.0.26.9047-1",
		},
		{
			name:     "amzn2 aarch64",
			url:      "https://example.com/mongodb-mms-automation-agent-107.0.23.8833-1.amzn2_aarch64.tar.gz",
			expected: "107.0.23.8833-1",
		},
		{
			name:     "linux x86_64",
			url:      "https://example.com/mongodb-mms-automation-agent-11.0.5.6963-1.linux_x86_64.tar.gz",
			expected: "11.0.5.6963-1",
		},
		{
			name:     "rhel8 ppc64le",
			url:      "https://example.com/mongodb-mms-automation-agent-13.10.0.8620-1.rhel8_ppc64le.tar.gz",
			expected: "13.10.0.8620-1",
		},
		{
			name:     "empty string",
			url:      "",
			expected: "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, agentVersionFromURL(tc.url))
		})
	}
}

func buildRsByProcessesHelper(rsName string, processes []om.Process) om.ReplicaSetWithProcesses {
	options := make([]automationconfig.MemberOptions, len(processes))
	return om.NewReplicaSetWithProcesses(
		om.NewReplicaSet(rsName, "6.0.0"),
		processes,
		options,
		nil,
	)
}

func createRSProcessesHelper(rsName string, count int) []om.Process {
	ps := make([]om.Process, count)
	for i := range count {
		spec := &mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: "6.0.0"}}
		ps[i] = om.NewMongodProcess(
			fmt.Sprintf("%s-%d", rsName, i),
			fmt.Sprintf("%s-%d.some.host", rsName, i),
			"fake-image", false,
			&mdbv1.AdditionalMongodConfig{},
			spec, "", nil, "", architectures.NonStatic,
		)
	}
	return ps
}

type failingOMConn struct {
	om.Connection
}

func (f failingOMConn) ReadDeployment(ctx context.Context) (om.Deployment, error) {
	return om.NewDeployment(), fmt.Errorf("forced error")
}

func TestCheckExternalMembersDrift_EmptyList(t *testing.T) {
	ctx := t.Context()
	conn := om.NewMockedOmConnection(om.NewDeployment())
	status := checkExternalMembersDrift(ctx, conn, nil)
	assert.True(t, status.IsOK())
}

func TestCheckExternalMembersDrift_MissingProcessInAC(t *testing.T) {
	ctx := t.Context()
	conn := om.NewMockedOmConnection(om.NewDeployment())
	externalMembers := []mdbv1.ExternalMember{
		{ProcessName: "not-in-ac", Hostname: "not-in-ac:27017", Type: "mongod"},
	}
	status := checkExternalMembersDrift(ctx, conn, externalMembers)
	assert.False(t, status.IsOK())
}

func TestCheckExternalMembersDrift_MatchingProcess(t *testing.T) {
	ctx := t.Context()
	d := om.NewDeployment()
	rs := buildRsByProcessesHelper("my-rs", createRSProcessesHelper("my-rs", 1))
	d.MergeReplicaSet(rs, nil, nil, nil, zap.S())

	conn := om.NewMockedOmConnection(d)
	externalMembers := []mdbv1.ExternalMember{
		{ProcessName: "my-rs-0", Hostname: "my-rs-0.some.host:27017", Type: "mongod", ReplicaSetName: "my-rs"},
	}
	status := checkExternalMembersDrift(ctx, conn, externalMembers)
	assert.True(t, status.IsOK())
}

func TestCheckExternalMembersDrift_HostnameMismatch(t *testing.T) {
	ctx := t.Context()
	d := om.NewDeployment()
	rs := buildRsByProcessesHelper("my-rs", createRSProcessesHelper("my-rs", 1))
	d.MergeReplicaSet(rs, nil, nil, nil, zap.S())

	conn := om.NewMockedOmConnection(d)
	externalMembers := []mdbv1.ExternalMember{
		{ProcessName: "my-rs-0", Hostname: "wrong-host:27017", Type: "mongod", ReplicaSetName: "my-rs"},
	}
	status := checkExternalMembersDrift(ctx, conn, externalMembers)
	assert.False(t, status.IsOK())
}

func TestValidateACForMigration_EmptyList(t *testing.T) {
	ctx := t.Context()
	conn := om.NewMockedOmConnection(om.NewDeployment())
	mdb := mongoDBForMigrationTest("my-rs", "my-ns", 0, nil)
	status := validateACForMigration(ctx, conn, mdb)
	assert.True(t, status.IsOK())
}

func TestValidateACForMigration_TLSModeSet(t *testing.T) {
	ctx := t.Context()
	d := om.NewDeployment()
	rs := buildRsByProcessesHelper("my-rs", createRSProcessesHelper("my-rs", 1))
	d.MergeReplicaSet(rs, nil, nil, nil, zap.S())
	d.GetProcesses()[0].EnsureNetConfig()["tls"] = map[string]any{"mode": "requireTLS"}

	conn := om.NewMockedOmConnection(d)
	mdb := mongoDBForMigrationTest("my-rs", "my-ns", 1, []mdbv1.ExternalMember{
		{ProcessName: "my-rs-0", Hostname: "my-rs-0.some.host:27017", Type: "mongod"},
	})
	status := validateACForMigration(ctx, conn, mdb)
	assert.True(t, status.IsOK())
}

func TestValidateACForMigration_TLSModeNotSet(t *testing.T) {
	ctx := t.Context()
	d := om.NewDeployment()
	rs := buildRsByProcessesHelper("my-rs", createRSProcessesHelper("my-rs", 1))
	d.MergeReplicaSet(rs, nil, nil, nil, zap.S())
	// NewMongodProcess sets tls.mode="disabled" by default; delete the key entirely
	// so net.tls.mode is absent, validateACForMigration rejects absent TLS, not just "disabled"
	delete(d.GetProcesses()[0].EnsureNetConfig(), "tls")

	conn := om.NewMockedOmConnection(d)
	mdb := mongoDBForMigrationTest("my-rs", "my-ns", 1, []mdbv1.ExternalMember{
		{ProcessName: "my-rs-0", Hostname: "my-rs-0.some.host:27017", Type: "mongod"},
	})
	status := validateACForMigration(ctx, conn, mdb)
	assert.False(t, status.IsOK())
}

func TestValidateACForMigration_ReadDeploymentError(t *testing.T) {
	ctx := t.Context()
	conn := failingOMConn{om.NewMockedOmConnection(om.NewDeployment())}
	mdb := mongoDBForMigrationTest("some-rs", "my-ns", 1, []mdbv1.ExternalMember{
		{ProcessName: "some-proc", Hostname: "some-proc:27017", Type: "mongod"},
	})
	status := validateACForMigration(ctx, conn, mdb)
	assert.False(t, status.IsOK())
}

// statusMsg extracts the error message from a workflow.Status via StatusOptions.
func statusMsg(st workflow.Status) string {
	opt, exists := status.GetOption(st.StatusOptions(), status.MessageOption{})
	if !exists {
		return ""
	}
	return opt.(status.MessageOption).Message
}

func TestValidateACForMigration_BoundarySeven_OK(t *testing.T) {
	ctx := t.Context()
	// 3 K8s voting + 4 voting external = 7, at boundary, should pass
	mdb := mongoDBForMigrationTest("my-rs", "my-ns", 3, fourExternalMembers())
	conn := newMigrationACConn(t, mdb, fourVotingExternals(), 3)

	st := validateACForMigration(ctx, conn, mdb)
	assert.True(t, st.IsOK(), "expected OK, got: %+v", st)
}

func TestValidateACForMigration_ScaleUpExceedsLimit(t *testing.T) {
	ctx := t.Context()
	// AC has 3 K8s voting + 4 voting external = 7 (at the limit). User scales spec.Members
	// from 3 to 4 → position 3 defaults to votes=1, pushing the total to 8. Newly voting = [3].
	mdb := mongoDBForMigrationTest("my-rs", "my-ns", 4, fourExternalMembers())
	conn := newMigrationACConn(t, mdb, fourVotingExternals(), 3)

	st := validateACForMigration(ctx, conn, mdb)
	require.False(t, st.IsOK())

	// Lock the whole error message: format, ordering, leading whitespace, all of it.
	expectedMsg := `"my-rs": this reconcile would result in 8 voting members (max: 7).
Currently voting in the Automation Config (7):
  1. ext-0 (external)
  2. ext-1 (external)
  3. ext-2 (external)
  4. ext-3 (external)
  5. k8s/my-ns/my-rs-0 (Kubernetes)
  6. k8s/my-ns/my-rs-1 (Kubernetes)
  7. k8s/my-ns/my-rs-2 (Kubernetes)
This reconcile would make the following Kubernetes member(s) voting:
  - spec.memberConfig[3]
To fix: revert 1 of the above memberConfig entries to votes=0 and priority="0".
If you wish to make more of the kubernetes members voting, make sure to remove one of the voting external members in the list above.`
	assert.Equal(t, expectedMsg, statusMsg(st))
}

func TestValidateACForMigration_TwoNewVotingPositionsExceedLimit(t *testing.T) {
	ctx := t.Context()
	// AC has 3 K8s voting + 4 voting external = 7. User scales to 5 K8s → newly voting [3, 4].
	// Post-reconcile = 9, excess = 2.
	mdb := mongoDBForMigrationTest("my-rs", "my-ns", 5, fourExternalMembers())
	conn := newMigrationACConn(t, mdb, fourVotingExternals(), 3)

	st := validateACForMigration(ctx, conn, mdb)
	require.False(t, st.IsOK())

	expectedMsg := `"my-rs": this reconcile would result in 9 voting members (max: 7).
Currently voting in the Automation Config (7):
  1. ext-0 (external)
  2. ext-1 (external)
  3. ext-2 (external)
  4. ext-3 (external)
  5. k8s/my-ns/my-rs-0 (Kubernetes)
  6. k8s/my-ns/my-rs-1 (Kubernetes)
  7. k8s/my-ns/my-rs-2 (Kubernetes)
This reconcile would make the following Kubernetes member(s) voting:
  - spec.memberConfig[3]
  - spec.memberConfig[4]
To fix: revert 2 of the above memberConfig entries to votes=0 and priority="0".
If you wish to make more of the kubernetes members voting, make sure to remove one of the voting external members in the list above.`
	assert.Equal(t, expectedMsg, statusMsg(st))
}

func TestValidateACForMigration_MemberConfigFlipExceedsLimit(t *testing.T) {
	ctx := t.Context()
	// AC has 5 K8s voting (positions 0..4) + 2 voting external = 7. AC also has K8s position 5
	// existing but non-voting. User sets spec.MemberConfig[5].votes=1. Post-reconcile = 6 K8s +
	// 2 ext = 8. Newly voting = [5]; excess = 1.
	mdb := mongoDBForMigrationTest("my-rs", "my-ns", 6, fourExternalMembers())
	v1 := 1
	p1 := "1"
	mdb.Spec.MemberConfig = []automationconfig.MemberOptions{
		{Votes: &v1, Priority: &p1},
		{Votes: &v1, Priority: &p1},
		{Votes: &v1, Priority: &p1},
		{Votes: &v1, Priority: &p1},
		{Votes: &v1, Priority: &p1},
		{Votes: &v1, Priority: &p1}, // user flipped position 5 from 0 → 1
	}

	// 2 voting externals + 2 non-voting externals; 6 K8s with position 5 non-voting in AC.
	externals := []om.ReplicaSetMember{
		externalRSMember("ext-0", 1), externalRSMember("ext-1", 1),
		externalRSMember("ext-2", 0), externalRSMember("ext-3", 0),
	}
	conn := newMigrationACConnWithK8sVotes(t, mdb, externals, 6, []int{1, 1, 1, 1, 1, 0})

	st := validateACForMigration(ctx, conn, mdb)
	require.False(t, st.IsOK())

	// Non-voting externals (ext-2, ext-3) and non-voting K8s (position 5) are absent from the
	// AC voting list. Only the single flipped position (5) is listed under "would make voting".
	expectedMsg := `"my-rs": this reconcile would result in 8 voting members (max: 7).
Currently voting in the Automation Config (7):
  1. ext-0 (external)
  2. ext-1 (external)
  3. k8s/my-ns/my-rs-0 (Kubernetes)
  4. k8s/my-ns/my-rs-1 (Kubernetes)
  5. k8s/my-ns/my-rs-2 (Kubernetes)
  6. k8s/my-ns/my-rs-3 (Kubernetes)
  7. k8s/my-ns/my-rs-4 (Kubernetes)
This reconcile would make the following Kubernetes member(s) voting:
  - spec.memberConfig[5]
To fix: revert 1 of the above memberConfig entries to votes=0 and priority="0".
If you wish to make more of the kubernetes members voting, make sure to remove one of the voting external members in the list above.`
	assert.Equal(t, expectedMsg, statusMsg(st))
}

func TestValidateACForMigration_NonVotingExternals_DoNotCount(t *testing.T) {
	ctx := t.Context()
	// 5 K8s voting + 3 non-voting externals = 5 voting → OK
	mdb := mongoDBForMigrationTest("my-rs", "my-ns", 5, []mdbv1.ExternalMember{
		{ProcessName: "ext-0", Hostname: "ext-0:27017", Type: "mongod"},
		{ProcessName: "ext-1", Hostname: "ext-1:27017", Type: "mongod"},
		{ProcessName: "ext-2", Hostname: "ext-2:27017", Type: "mongod"},
	})
	conn := newMigrationACConn(t, mdb, []om.ReplicaSetMember{
		externalRSMember("ext-0", 0), externalRSMember("ext-1", 0), externalRSMember("ext-2", 0),
	}, 5)

	st := validateACForMigration(ctx, conn, mdb)
	assert.True(t, st.IsOK(), "expected OK, got: %+v", st)
}

func TestValidateACForMigration_NonVotingK8sMembersViaConfig_NotCounted(t *testing.T) {
	ctx := t.Context()
	// 3 voting K8s (positions 0-2 via MemberConfig) + 2 non-voting K8s (positions 3-4)
	// + 4 voting external = 7 → OK
	mdb := mongoDBForMigrationTest("my-rs", "my-ns", 5, fourExternalMembers())
	v0 := 0
	v1 := 1
	p0 := "0"
	p1 := "1"
	mdb.Spec.MemberConfig = []automationconfig.MemberOptions{
		{Votes: &v1, Priority: &p1},
		{Votes: &v1, Priority: &p1},
		{Votes: &v1, Priority: &p1},
		{Votes: &v0, Priority: &p0},
		{Votes: &v0, Priority: &p0},
	}
	conn := newMigrationACConn(t, mdb, fourVotingExternals(), 5)

	st := validateACForMigration(ctx, conn, mdb)
	assert.True(t, st.IsOK(), "expected OK, got: %+v", st)
}

// mongoDBForMigrationTest builds a minimal *mdbv1.MongoDB suitable for the migration validator.
// The validator only reads Name, Namespace, and Spec.{Members,MemberConfig,ExternalMembers,
// ResourceType}, so we leave everything else at zero values.
func mongoDBForMigrationTest(name, namespace string, members int, externalMembers []mdbv1.ExternalMember) *mdbv1.MongoDB {
	return &mdbv1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: mdbv1.MongoDbSpec{
			DbCommonSpec:    mdbv1.DbCommonSpec{ResourceType: mdbv1.ReplicaSet},
			Members:         members,
			ExternalMembers: externalMembers,
		},
	}
}

// newMigrationACConn builds an Ops Manager connection whose deployment has the migration-shaped
// replica set: externalMembers first (with low _ids 0..N-1) followed by k8sCount K8s members
// (with _ids starting at len(externalMembers)). K8s member names use the k8s/<namespace>/...
// naming scheme, which matches the names computePostReconcileVoting expects to find. TLS mode is
// set on the first process so the TLS check passes. By default each K8s member is voting.
func newMigrationACConn(t *testing.T, mdb *mdbv1.MongoDB, externalMembers []om.ReplicaSetMember, k8sCount int) om.Connection {
	t.Helper()
	k8sVotes := make([]int, k8sCount)
	for i := range k8sVotes {
		k8sVotes[i] = 1
	}
	return newMigrationACConnWithK8sVotes(t, mdb, externalMembers, k8sCount, k8sVotes)
}

// newMigrationACConnWithK8sVotes is like newMigrationACConn but lets the caller specify per-K8s
// member votes in the AC. len(k8sVotes) must equal k8sCount.
func newMigrationACConnWithK8sVotes(t *testing.T, mdb *mdbv1.MongoDB, externalMembers []om.ReplicaSetMember, k8sCount int, k8sVotes []int) om.Connection {
	t.Helper()
	require.Equal(t, k8sCount, len(k8sVotes), "k8sVotes must have one entry per K8s member")

	d := om.NewDeployment()
	rsName := mdb.GetReplicaSetName()
	// Build K8s processes with the prefixed names the validator computes.
	rs := buildRsByProcessesHelper(rsName, createK8sProcessesForMigrationTest(rsName, mdb.Namespace, k8sCount))
	d.MergeReplicaSet(rs, nil, nil, nil, zap.S())
	d.GetProcesses()[0].EnsureNetConfig()["tls"] = map[string]any{"mode": "requireTLS"}

	// Apply per-K8s voting state (default 1; tests may set 0 for non-voting).
	acRS := d.GetReplicaSetByName(rsName)
	for i, m := range acRS.Members() {
		m["votes"] = k8sVotes[i]
		if k8sVotes[i] == 0 {
			m["priority"] = float32(0)
		}
	}

	// Prepend external members at the start of the RS member list with low _ids, shifting
	// existing K8s members' _ids upward to match production behaviour (externals are pre-existing
	// in OM, K8s members get _ids starting from MAX(external _id) + 1).
	prependExternalMembersForTest(d, rsName, externalMembers...)

	return om.NewMockedOmConnection(d)
}

// createK8sProcessesForMigrationTest builds K8s processes whose Process.Name() equals
// process.PodNameToProcessName(dns.GetPodName(rsName, i), namespace), i.e. "k8s/<ns>/<rs>-<i>".
// This matches the name format computePostReconcileVoting expects when looking up K8s members in
// the AC.
func createK8sProcessesForMigrationTest(rsName, namespace string, count int) []om.Process {
	ps := make([]om.Process, count)
	for i := range count {
		spec := &mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: "6.0.0"}}
		processName := process.PodNameToProcessName(dns.GetPodName(rsName, i), namespace)
		ps[i] = om.NewMongodProcess(
			processName,
			fmt.Sprintf("%s-%d.some.host", rsName, i),
			"fake-image", false,
			&mdbv1.AdditionalMongodConfig{},
			spec, "", nil, "", architectures.NonStatic,
		)
	}
	return ps
}

func externalRSMember(host string, votes int) om.ReplicaSetMember {
	return om.ReplicaSetMember{
		"_id":      0, // overwritten by prependExternalMembersForTest
		"host":     host,
		"votes":    votes,
		"priority": float32(1),
	}
}

// prependExternalMembersForTest inserts external members at the START of the RS member list,
// shifting existing (K8s) members' _ids upward. Matches production where externals are
// pre-existing in OM with low _ids and K8s members get higher _ids assigned afterwards.
func prependExternalMembersForTest(d om.Deployment, rsName string, externalMembers ...om.ReplicaSetMember) {
	rs := d.GetReplicaSetByName(rsName)
	existing := rs.Members()
	newMembers := make([]om.ReplicaSetMember, 0, len(externalMembers)+len(existing))
	for i, m := range externalMembers {
		m["_id"] = i
		newMembers = append(newMembers, m)
	}
	for i, m := range existing {
		m["_id"] = len(externalMembers) + i
		newMembers = append(newMembers, m)
	}
	rs["members"] = newMembers
}

// fourExternalMembers returns four canonical spec.ExternalMember entries (ext-0..ext-3).
func fourExternalMembers() []mdbv1.ExternalMember {
	return []mdbv1.ExternalMember{
		{ProcessName: "ext-0", Hostname: "ext-0:27017", Type: "mongod"},
		{ProcessName: "ext-1", Hostname: "ext-1:27017", Type: "mongod"},
		{ProcessName: "ext-2", Hostname: "ext-2:27017", Type: "mongod"},
		{ProcessName: "ext-3", Hostname: "ext-3:27017", Type: "mongod"},
	}
}

// fourVotingExternals returns four AC RS members named ext-0..ext-3 with votes=1.
func fourVotingExternals() []om.ReplicaSetMember {
	return []om.ReplicaSetMember{
		externalRSMember("ext-0", 1), externalRSMember("ext-1", 1),
		externalRSMember("ext-2", 1), externalRSMember("ext-3", 1),
	}
}

func TestCheckExternalMembersDrift_ShardedMongosProcess(t *testing.T) {
	ctx := t.Context()
	d := om.NewDeployment()
	configRs := om.NewReplicaSetWithProcesses(
		om.NewReplicaSet("myCluster-config", "6.0.0"),
		createRSProcessesHelper("myCluster-config", 1),
		[]automationconfig.MemberOptions{{}},
		nil,
	)
	mongosProc := om.NewMongosProcess(
		"myCluster-mongos-0", "myCluster-mongos-0.some.host",
		"fake-image", false,
		&mdbv1.AdditionalMongodConfig{},
		&mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: "6.0.0"}},
		"", nil, "", architectures.NonStatic,
	)
	_, err := d.MergeShardedCluster(om.DeploymentShardedClusterMergeOptions{
		Name:            "myCluster",
		MongosProcesses: []om.Process{mongosProc},
		ConfigServerRs:  configRs,
		Shards:          []om.ReplicaSetWithProcesses{},
	})
	require.NoError(t, err)

	conn := om.NewMockedOmConnection(d)
	externalMembers := []mdbv1.ExternalMember{
		{ProcessName: "myCluster-mongos-0", Hostname: "myCluster-mongos-0.some.host:27017", Type: "mongos"},
	}
	status := checkExternalMembersDrift(ctx, conn, externalMembers)
	assert.True(t, status.IsOK())
}

func TestCheckExternalMembersDrift_ShardedMongodWithReplicaSetName(t *testing.T) {
	ctx := t.Context()
	d := om.NewDeployment()
	configRs := om.NewReplicaSetWithProcesses(
		om.NewReplicaSet("myCluster-config", "6.0.0"),
		createRSProcessesHelper("myCluster-config", 1),
		[]automationconfig.MemberOptions{{}},
		nil,
	)
	_, err := d.MergeShardedCluster(om.DeploymentShardedClusterMergeOptions{
		Name:            "myCluster",
		MongosProcesses: []om.Process{},
		ConfigServerRs:  configRs,
		Shards:          []om.ReplicaSetWithProcesses{},
	})
	require.NoError(t, err)

	conn := om.NewMockedOmConnection(d)
	externalMembers := []mdbv1.ExternalMember{
		{ProcessName: "myCluster-config-0", Hostname: "myCluster-config-0.some.host:27017", Type: "mongod", ReplicaSetName: "myCluster-config"},
	}
	status := checkExternalMembersDrift(ctx, conn, externalMembers)
	assert.True(t, status.IsOK())
}

func TestCheckExternalMembersDrift_ShardedMongodWrongReplicaSetName(t *testing.T) {
	ctx := t.Context()
	d := om.NewDeployment()
	configRs := om.NewReplicaSetWithProcesses(
		om.NewReplicaSet("myCluster-config", "6.0.0"),
		createRSProcessesHelper("myCluster-config", 1),
		[]automationconfig.MemberOptions{{}},
		nil,
	)
	_, err := d.MergeShardedCluster(om.DeploymentShardedClusterMergeOptions{
		Name:            "myCluster",
		MongosProcesses: []om.Process{},
		ConfigServerRs:  configRs,
		Shards:          []om.ReplicaSetWithProcesses{},
	})
	require.NoError(t, err)

	conn := om.NewMockedOmConnection(d)
	externalMembers := []mdbv1.ExternalMember{
		{ProcessName: "myCluster-config-0", Hostname: "myCluster-config-0.some.host:27017", Type: "mongod", ReplicaSetName: "wrong-rs"},
	}
	status := checkExternalMembersDrift(ctx, conn, externalMembers)
	assert.False(t, status.IsOK())
}

func TestValidateACForMigration_ShardedCluster_TLSModeSet(t *testing.T) {
	ctx := t.Context()
	d := om.NewDeployment()
	configRs := om.NewReplicaSetWithProcesses(
		om.NewReplicaSet("myCluster-config", "6.0.0"),
		createRSProcessesHelper("myCluster-config", 1),
		[]automationconfig.MemberOptions{{}},
		nil,
	)
	mongosProc := om.NewMongosProcess(
		"myCluster-mongos-0", "myCluster-mongos-0.some.host",
		"fake-image", false,
		&mdbv1.AdditionalMongodConfig{},
		&mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{Version: "6.0.0"}},
		"", nil, "", architectures.NonStatic,
	)
	_, err := d.MergeShardedCluster(om.DeploymentShardedClusterMergeOptions{
		Name:            "myCluster",
		MongosProcesses: []om.Process{mongosProc},
		ConfigServerRs:  configRs,
		Shards:          []om.ReplicaSetWithProcesses{},
	})
	require.NoError(t, err)

	// Both process types have net.tls.mode set.
	for _, p := range d.GetProcesses() {
		p.EnsureNetConfig()["tls"] = map[string]any{"mode": "disabled"}
	}

	conn := om.NewMockedOmConnection(d)
	mdb := &mdbv1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: "myCluster"},
		Spec: mdbv1.MongoDbSpec{
			DbCommonSpec: mdbv1.DbCommonSpec{ResourceType: mdbv1.ShardedCluster},
			ExternalMembers: []mdbv1.ExternalMember{
				{ProcessName: "myCluster-mongos-0", Hostname: "myCluster-mongos-0.some.host:27017", Type: "mongos"},
				{ProcessName: "myCluster-config-0", Hostname: "myCluster-config-0.some.host:27017", Type: "mongod", ReplicaSetName: "myCluster-config"},
			},
		},
	}
	status := validateACForMigration(ctx, conn, mdb)
	assert.True(t, status.IsOK())
}

func TestValidateVotingLimitSharded_ConfigServerExceedsLimit(t *testing.T) {
	// 3 voting external config server members + 5 K8s config server members = 8 → error.
	sc := newShardedMDBForVotingTest("myCluster", 5, 1)
	d := buildShardedDeploymentForVotingTest(t, sc, 3)
	st := validateVotingLimitSharded(sc, d)
	require.False(t, st.IsOK())
	msg := statusMsg(st)
	assert.Contains(t, msg, "8 voting members")
	assert.Contains(t, msg, "myCluster-config")
}

func TestValidateVotingLimitSharded_ConfigServerUnderLimit(t *testing.T) {
	// 3 voting external + 3 K8s = 6 → OK.
	sc := newShardedMDBForVotingTest("myCluster", 3, 1)
	d := buildShardedDeploymentForVotingTest(t, sc, 3)
	st := validateVotingLimitSharded(sc, d)
	assert.True(t, st.IsOK())
}

func TestValidateVotingLimitSharded_ConfigServerNonVotingK8s(t *testing.T) {
	// 5 external voting + 5 K8s all non-voting via MemberConfig = 5 → OK.
	v0 := 0
	p0 := "0"
	sc := newShardedMDBForVotingTest("myCluster", 5, 1)
	sc.Spec.MemberConfig = make([]automationconfig.MemberOptions, 5)
	for i := range sc.Spec.MemberConfig {
		sc.Spec.MemberConfig[i] = automationconfig.MemberOptions{Votes: &v0, Priority: &p0}
	}
	d := buildShardedDeploymentForVotingTest(t, sc, 5)
	st := validateVotingLimitSharded(sc, d)
	assert.True(t, st.IsOK())
}

func TestValidateVotingLimitSharded_ShardExceedsLimit(t *testing.T) {
	// Shard 0: 3 voting external + 5 K8s = 8 → error.
	sc := newShardedMDBForVotingTest("myCluster", 1, 5)
	sc.Spec.ExternalMembers = append(sc.Spec.ExternalMembers,
		mdbv1.ExternalMember{ProcessName: "myCluster-0-0", Hostname: "shard-0:27017", Type: "mongod", ReplicaSetName: "myCluster-0"},
		mdbv1.ExternalMember{ProcessName: "myCluster-0-1", Hostname: "shard-1:27017", Type: "mongod", ReplicaSetName: "myCluster-0"},
		mdbv1.ExternalMember{ProcessName: "myCluster-0-2", Hostname: "shard-2:27017", Type: "mongod", ReplicaSetName: "myCluster-0"},
	)
	d := buildShardedDeploymentForVotingTest(t, sc, 3)
	st := validateVotingLimitSharded(sc, d)
	require.False(t, st.IsOK())
	msg := statusMsg(st)
	assert.Contains(t, msg, "8 voting members")
	assert.Contains(t, msg, "myCluster-0")
}

func TestValidateVotingLimitSharded_MongosNotCounted(t *testing.T) {
	// Mongos external members must not contribute to RS voting counts.
	sc := newShardedMDBForVotingTest("myCluster", 3, 1)
	for i := range sc.Spec.ExternalMembers {
		if sc.Spec.ExternalMembers[i].Type == "mongod" {
			sc.Spec.ExternalMembers[i].Type = "mongos"
			sc.Spec.ExternalMembers[i].ReplicaSetName = ""
		}
	}
	d := buildShardedDeploymentForVotingTest(t, sc, 0)
	st := validateVotingLimitSharded(sc, d)
	assert.True(t, st.IsOK())
}

// newShardedMDBForVotingTest builds a minimal sharded cluster MongoDB with configServerCount K8s
// config server members and mongodsPerShard K8s shard members. External members are 3 voting
// config server mongods.
func newShardedMDBForVotingTest(name string, configServerCount, mongodsPerShard int) *mdbv1.MongoDB {
	return &mdbv1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: mdbv1.MongoDbSpec{
			DbCommonSpec: mdbv1.DbCommonSpec{ResourceType: mdbv1.ShardedCluster},
			MongodbShardedClusterSizeConfig: status.MongodbShardedClusterSizeConfig{
				ShardCount:           1,
				MongodsPerShardCount: mongodsPerShard,
				ConfigServerCount:    configServerCount,
			},
			ExternalMembers: []mdbv1.ExternalMember{
				{ProcessName: name + "-config-0", Hostname: "cfg-0:27017", Type: "mongod", ReplicaSetName: name + "-config"},
				{ProcessName: name + "-config-1", Hostname: "cfg-1:27017", Type: "mongod", ReplicaSetName: name + "-config"},
				{ProcessName: name + "-config-2", Hostname: "cfg-2:27017", Type: "mongod", ReplicaSetName: name + "-config"},
			},
		},
	}
}

// buildShardedDeploymentForVotingTest creates an OM deployment with a config server RS containing
// configVotingExternal voting external members and a shard RS containing shardVotingExternal voting
// external members. TLS mode is set so the TLS check passes.
func buildShardedDeploymentForVotingTest(t *testing.T, sc *mdbv1.MongoDB, shardVotingExternal int) om.Deployment {
	t.Helper()
	configRsName := sc.ConfigRsName()
	shardRsName := sc.ShardName(0)

	configExternalProcs := createRSProcessesHelper(configRsName, 3)
	configRS := om.NewReplicaSetWithProcesses(
		om.NewReplicaSet(configRsName, "6.0.0"),
		configExternalProcs,
		[]automationconfig.MemberOptions{{}, {}, {}},
		nil,
	)

	shardExternalProcs := createRSProcessesHelper(shardRsName, shardVotingExternal)
	shardOpts := make([]automationconfig.MemberOptions, shardVotingExternal)
	for i := range shardOpts {
		shardOpts[i] = automationconfig.MemberOptions{}
	}
	shardRS := om.NewReplicaSetWithProcesses(
		om.NewReplicaSet(shardRsName, "6.0.0"),
		shardExternalProcs,
		shardOpts,
		nil,
	)

	d := om.NewDeployment()
	_, err := d.MergeShardedCluster(om.DeploymentShardedClusterMergeOptions{
		Name:            sc.Name,
		ConfigServerRs:  configRS,
		Shards:          []om.ReplicaSetWithProcesses{shardRS},
		MongosProcesses: []om.Process{},
	})
	require.NoError(t, err)

	for _, p := range d.GetProcesses() {
		p.EnsureNetConfig()["tls"] = map[string]any{"mode": "requireTLS"}
	}
	return d
}

func TestCheckIfHasExcessProcesses_ReadDeploymentError(t *testing.T) {
	ctx := t.Context()
	conn := failingOMConn{om.NewMockedOmConnection(om.NewDeployment())}
	status := checkIfHasExcessProcesses(ctx, conn, "my-rs", nil, zap.S())
	assert.False(t, status.IsOK())
}

func TestCheckIfHasExcessProcesses_SingleResource(t *testing.T) {
	ctx := t.Context()
	d := om.NewDeployment()
	rs := buildRsByProcessesHelper("my-rs", createRSProcessesHelper("my-rs", 2))
	d.MergeReplicaSet(rs, nil, nil, nil, zap.S())

	conn := om.NewMockedOmConnection(d)
	status := checkIfHasExcessProcesses(ctx, conn, "my-rs", nil, zap.S())
	assert.True(t, status.IsOK())
}

func TestCheckIfHasExcessProcesses_MultipleResources(t *testing.T) {
	ctx := t.Context()
	d := om.NewDeployment()
	rs1 := buildRsByProcessesHelper("my-rs", createRSProcessesHelper("my-rs", 1))
	rs2 := buildRsByProcessesHelper("other-rs", createRSProcessesHelper("other-rs", 1))
	d.MergeReplicaSet(rs1, nil, nil, nil, zap.S())
	d.MergeReplicaSet(rs2, nil, nil, nil, zap.S())

	conn := om.NewMockedOmConnection(d)
	status := checkIfHasExcessProcesses(ctx, conn, "my-rs", nil, zap.S())
	assert.False(t, status.IsOK())
}

func TestGetReplicaSetProcessIdsFromReplicaSets_NotFound(t *testing.T) {
	d := om.NewDeployment()
	result := getReplicaSetProcessIdsFromReplicaSets("nonexistent-rs", d)
	assert.Empty(t, result)
}

func TestGetReplicaSetProcessIdsFromReplicaSets_Found(t *testing.T) {
	d := om.NewDeployment()
	rs := buildRsByProcessesHelper("my-rs", createRSProcessesHelper("my-rs", 3))
	d.MergeReplicaSet(rs, nil, nil, nil, zap.S())

	result := getReplicaSetProcessIdsFromReplicaSets("my-rs", d)

	assert.Len(t, result, 3)
	assert.Contains(t, result, "my-rs-0")
	assert.Contains(t, result, "my-rs-1")
	assert.Contains(t, result, "my-rs-2")
	assert.Equal(t, 0, result["my-rs-0"])
	assert.Equal(t, 1, result["my-rs-1"])
	assert.Equal(t, 2, result["my-rs-2"])
}

// TestValidateVotingLimitSharded_ShardNonVotingK8sViaMemberConfig verifies spec.memberConfig is
// honoured for shard members in single cluster topology.
func TestValidateVotingLimitSharded_ShardNonVotingK8sViaMemberConfig(t *testing.T) {
	v0 := 0
	p0 := "0"
	sc := newShardedMDBForVotingTest("myCluster", 1, 5)
	sc.Spec.ExternalMembers = append(sc.Spec.ExternalMembers,
		mdbv1.ExternalMember{ProcessName: "myCluster-0-0", Hostname: "shard-0:27017", Type: "mongod", ReplicaSetName: "myCluster-0"},
		mdbv1.ExternalMember{ProcessName: "myCluster-0-1", Hostname: "shard-1:27017", Type: "mongod", ReplicaSetName: "myCluster-0"},
		mdbv1.ExternalMember{ProcessName: "myCluster-0-2", Hostname: "shard-2:27017", Type: "mongod", ReplicaSetName: "myCluster-0"},
	)
	sc.Spec.MemberConfig = make([]automationconfig.MemberOptions, 5)
	for i := range sc.Spec.MemberConfig {
		sc.Spec.MemberConfig[i] = automationconfig.MemberOptions{Votes: &v0, Priority: &p0}
	}
	d := buildShardedDeploymentForVotingTest(t, sc, 3)
	st := validateVotingLimitSharded(sc, d)
	assert.True(t, st.IsOK())
}

// TestValidateVotingLimitSharded_ShardNonVotingK8sViaShardOverride verifies that shardOverrides
// memberConfig is honoured for shard members in single cluster topology.
func TestValidateVotingLimitSharded_ShardNonVotingK8sViaShardOverride(t *testing.T) {
	v0 := 0
	p0 := "0"
	sc := newShardedMDBForVotingTest("myCluster", 1, 5)
	sc.Spec.ExternalMembers = append(sc.Spec.ExternalMembers,
		mdbv1.ExternalMember{ProcessName: "myCluster-0-0", Hostname: "shard-0:27017", Type: "mongod", ReplicaSetName: "myCluster-0"},
		mdbv1.ExternalMember{ProcessName: "myCluster-0-1", Hostname: "shard-1:27017", Type: "mongod", ReplicaSetName: "myCluster-0"},
		mdbv1.ExternalMember{ProcessName: "myCluster-0-2", Hostname: "shard-2:27017", Type: "mongod", ReplicaSetName: "myCluster-0"},
	)
	overrideMemberConfig := make([]automationconfig.MemberOptions, 5)
	for i := range overrideMemberConfig {
		overrideMemberConfig[i] = automationconfig.MemberOptions{Votes: &v0, Priority: &p0}
	}
	sc.Spec.ShardOverrides = []mdbv1.ShardOverride{{ShardNames: []string{"myCluster-0"}, MemberConfig: overrideMemberConfig}}
	d := buildShardedDeploymentForVotingTest(t, sc, 3)
	st := validateVotingLimitSharded(sc, d)
	assert.True(t, st.IsOK())
}

// TestValidateShardedACIdentity verifies that the resolved AC names are required to match the
// existing sharded cluster in the AC during migration.
func TestValidateShardedACIdentity(t *testing.T) {
	sc := newShardedMDBForVotingTest("myCluster", 1, 1)
	d := buildShardedDeploymentForVotingTest(t, sc, 1)

	assert.True(t, validateShardedACIdentity(sc, d).IsOK())

	wrongClusterName := sc.DeepCopy()
	wrongClusterName.Spec.ShardedClusterNameOverride = "other-cluster"
	st := validateShardedACIdentity(wrongClusterName, d)
	require.False(t, st.IsOK())
	assert.Contains(t, statusMsg(st), "does not contain a sharded cluster named other-cluster")

	wrongConfigName := sc.DeepCopy()
	wrongConfigName.Spec.ConfigServerNameOverride = "vm-config"
	st = validateShardedACIdentity(wrongConfigName, d)
	require.False(t, st.IsOK())
	assert.Contains(t, statusMsg(st), "config server replica set")

	wrongShardRs := sc.DeepCopy()
	wrongShardRs.Spec.ShardNameOverrides = []mdbv1.ShardNameOverride{{ShardName: "myCluster-0", ShardId: "vm-0", ReplicaSetName: "vm-0"}}
	st = validateShardedACIdentity(wrongShardRs, d)
	require.False(t, st.IsOK())
	assert.Contains(t, statusMsg(st), "no shard with replica set name vm-0")

	// The merge matches shards by _id, so a correct replicaSetName paired with a wrong shardId is rejected.
	wrongShardId := sc.DeepCopy()
	wrongShardId.Spec.ShardNameOverrides = []mdbv1.ShardNameOverride{{ShardName: "myCluster-0", ShardId: "vm-id", ReplicaSetName: "myCluster-0"}}
	st = validateShardedACIdentity(wrongShardId, d)
	require.False(t, st.IsOK())
	assert.Contains(t, statusMsg(st), "spec.shardNameOverrides specifies shardId vm-id")
}

// TestValidateShardedACIdentity_UncoveredACShard verifies that an AC shard the resource does not
// resolve to is rejected instead of being silently drained by the merge.
func TestValidateShardedACIdentity_UncoveredACShard(t *testing.T) {
	sc := newShardedMDBForVotingTest("myCluster", 1, 1)

	d := om.NewDeployment()
	d["sharding"] = []om.ShardedCluster{{
		"name":                sc.Name,
		"configServerReplica": sc.ConfigRsName(),
		"shards": []om.Shard{
			{"_id": "myCluster-0", "rs": "myCluster-0"},
			{"_id": "vm-extra", "rs": "vm-extra"},
		},
	}}
	st := validateShardedACIdentity(sc, d)
	require.False(t, st.IsOK())
	assert.Contains(t, statusMsg(st), "vm-extra")
	assert.Contains(t, statusMsg(st), "does not cover")

	// A covered replica set name whose AC _id differs from the resolved _id is rejected as well.
	d["sharding"] = []om.ShardedCluster{{
		"name":                sc.Name,
		"configServerReplica": sc.ConfigRsName(),
		"shards":              []om.Shard{{"_id": "weird-id", "rs": "myCluster-0"}},
	}}
	st = validateShardedACIdentity(sc, d)
	require.False(t, st.IsOK())
	assert.Contains(t, statusMsg(st), "the resource resolves to _id myCluster-0")
}

// TestValidateRSACIdentity verifies the AC must contain a replica set under the resolved name during migration.
func TestValidateRSACIdentity(t *testing.T) {
	d := om.NewDeployment()
	rs := buildRsByProcessesHelper("vm-rs", createRSProcessesHelper("vm-rs", 3))
	d.MergeReplicaSet(rs, nil, nil, nil, zap.S())

	mdb := &mdbv1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: "my-rs"},
		Spec: mdbv1.MongoDbSpec{
			DbCommonSpec:           mdbv1.DbCommonSpec{ResourceType: mdbv1.ReplicaSet},
			ReplicaSetNameOverride: "vm-rs",
		},
	}
	acRs, st := validateRSACIdentity(mdb, d)
	assert.True(t, st.IsOK())
	require.NotNil(t, acRs)
	assert.Equal(t, "vm-rs", acRs.Name())

	mdb.Spec.ReplicaSetNameOverride = ""
	acRs, st = validateRSACIdentity(mdb, d)
	require.False(t, st.IsOK())
	assert.Nil(t, acRs)
	assert.Contains(t, statusMsg(st), "does not contain a replica set named my-rs")
}

// TestValidateVotingLimitRS exercises the voting limit check directly with the looked up replica set.
func TestValidateVotingLimitRS(t *testing.T) {
	ctx := t.Context()
	mdb := mongoDBForMigrationTest("my-rs", "my-ns", 3, fourExternalMembers())
	conn := newMigrationACConn(t, mdb, fourVotingExternals(), 3)
	deployment, err := conn.ReadDeployment(ctx)
	require.NoError(t, err)
	rs := deployment.GetReplicaSetByName(mdb.GetReplicaSetName())
	require.NotNil(t, rs)

	// 3 K8s voting plus 4 voting external members is exactly at the limit.
	assert.True(t, validateVotingLimitRS(mdb, rs).IsOK())

	// Scaling spec members to 4 makes position 3 voting and pushes the total to 8.
	mdb.Spec.Members = 4
	st := validateVotingLimitRS(mdb, rs)
	require.False(t, st.IsOK())
	assert.Contains(t, statusMsg(st), "8 voting members")
}

// TestStatusWarningsAreStored covers the plumbing behind the warnings a controller sets on its
// resource: they land in the status the operator stores, and an update that sets none clears what an
// earlier one set. The controllers set them once per reconcile, which is what makes a warning
// disappear when the settings behind it change.
func TestStatusWarningsAreStored(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Name: "mdb", Namespace: "ns"}

	// operator-managed certificates on, the client block configured, and SCRAM everywhere: the client
	// settings have no effect, so the operator has something to warn about.
	rs := mdbv1.NewReplicaSetBuilder().SetName(key.Name).SetNamespace(key.Namespace).Build()
	rs.Spec.Security.ManagedCertificate = &mdbv1.ManagedCertificate{Client: &mdbv1.CertificateConfig{}}
	rs.Spec.Security.Authentication = &mdbv1.Authentication{Enabled: true, InternalCluster: util.SCRAM}

	kubeClient, _ := mock.NewDefaultFakeClient(rs)
	commonController := NewReconcileCommonController(ctx, kubeClient, nil)

	rs.SetWarnings(certs.UnusedClientConfigured(rs))
	_, err := commonController.updateStatus(ctx, rs, workflow.OK(), zap.S())
	require.NoError(t, err)

	t.Run("the warning is stored on the resource, not only set in memory", func(t *testing.T) {
		stored := &mdbv1.MongoDB{}
		require.NoError(t, kubeClient.Get(ctx, key, stored))
		require.Len(t, stored.Status.Warnings, 1)
		assert.Contains(t, string(stored.Status.Warnings[0]), "spec.managedCertificate.client is set even though the deployment doesn't use x509 for internal")
	})

	t.Run("an update that sets no warnings clears them", func(t *testing.T) {
		rs.Spec.Security.Authentication = &mdbv1.Authentication{Enabled: true, InternalCluster: util.X509}
		rs.SetWarnings(certs.UnusedClientConfigured(rs))
		_, err := commonController.updateStatus(ctx, rs, workflow.OK(), zap.S())
		require.NoError(t, err)

		stored := &mdbv1.MongoDB{}
		require.NoError(t, kubeClient.Get(ctx, key, stored))
		assert.Empty(t, stored.Status.Warnings)
	})
}

func TestLogAgentErrors(t *testing.T) {
	tests := []struct {
		name                string
		processes           []om.ProcessStatus
		readError           error
		expectedErrors      []map[string]any
		expectedReadFailure bool
	}{
		{
			name: "error of a prefixed pod of the resource is logged",
			processes: []om.ProcessStatus{
				{Name: "k8s/ns/rs-0", LastGoalVersionAchieved: 0, ErrorCode: 106, ErrorString: "could not connect to member"},
			},
			expectedErrors: []map[string]any{
				{"process": "k8s/ns/rs-0", "errorCode": int64(106), "error": "could not connect to member"},
			},
		},
		{
			name: "error of a legacy pod of the resource is logged",
			processes: []om.ProcessStatus{
				{Name: "rs-0", LastGoalVersionAchieved: 0, ErrorCode: 106, ErrorString: "could not connect to member"},
			},
			expectedErrors: []map[string]any{
				{"process": "rs-0", "errorCode": int64(106), "error": "could not connect to member"},
			},
		},
		{
			name: "error of a process of another resource is ignored",
			processes: []om.ProcessStatus{
				{Name: "k8s/ns/other-0", LastGoalVersionAchieved: 0, ErrorCode: 106, ErrorString: "boom"},
			},
		},
		{
			name: "error of a process at goal is ignored",
			processes: []om.ProcessStatus{
				{Name: "k8s/ns/rs-0", LastGoalVersionAchieved: 1, ErrorCode: 106, ErrorString: "boom"},
			},
		},
		{
			name: "blank error is ignored",
			processes: []om.ProcessStatus{
				{Name: "k8s/ns/rs-0", LastGoalVersionAchieved: 0, ErrorCode: 106, ErrorString: " \n\t "},
			},
		},
		{
			name:      "no processes",
			processes: nil,
		},
		{
			name:                "read error is logged as a warning",
			readError:           xerrors.New("boom"),
			expectedReadFailure: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := om.NewMockedOmConnection(om.NewDeployment())
			conn.ReadAutomationStatusFunc = func() (*om.AutomationStatus, error) {
				if tt.readError != nil {
					return nil, tt.readError
				}
				return &om.AutomationStatus{GoalVersion: 1, Processes: tt.processes}, nil
			}
			core, logs := observer.New(zap.WarnLevel)
			controller := &ReconcileCommonController{agentErrorsThrottle: util.NewThrottle(time.Hour)}

			controller.logAgentErrors(context.Background(), &metav1.ObjectMeta{Namespace: "ns", Name: "rs"}, conn, zap.New(core).Sugar())

			errorEntries := logs.FilterMessage("MongoDB agent reported an error").All()
			require.Len(t, errorEntries, len(tt.expectedErrors))
			for i, expectedFields := range tt.expectedErrors {
				assert.Equal(t, zapcore.WarnLevel, errorEntries[i].Level)
				assert.Equal(t, expectedFields, errorEntries[i].ContextMap())
			}

			readFailureEntries := logs.FilterMessage("failed to read agent errors: boom").All()
			if tt.expectedReadFailure {
				require.Len(t, readFailureEntries, 1)
				return
			}
			require.Empty(t, readFailureEntries)
		})
	}
}

func TestLogAgentErrors_ThrottlesPerResource(t *testing.T) {
	nsRS := types.NamespacedName{Namespace: "ns", Name: "rs"}
	nsOther := types.NamespacedName{Namespace: "ns", Name: "other"}
	otherRS := types.NamespacedName{Namespace: "other", Name: "rs"}

	tests := []struct {
		name             string
		calls            []types.NamespacedName
		expectedReads    int
		expectedLogCount int
	}{
		{
			name:             "repeated calls for the same resource read the status and log once",
			calls:            []types.NamespacedName{nsRS, nsRS},
			expectedReads:    1,
			expectedLogCount: 1,
		},
		{
			name:             "another resource has its own budget",
			calls:            []types.NamespacedName{nsRS, nsOther},
			expectedReads:    2,
			expectedLogCount: 2,
		},
		{
			name:             "the same name in another namespace is another resource",
			calls:            []types.NamespacedName{nsRS, otherRS},
			expectedReads:    2,
			expectedLogCount: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reads := 0
			conn := om.NewMockedOmConnection(om.NewDeployment())
			conn.ReadAutomationStatusFunc = func() (*om.AutomationStatus, error) {
				reads++
				return &om.AutomationStatus{GoalVersion: 1, Processes: []om.ProcessStatus{
					{Name: "k8s/ns/rs-0", ErrorCode: 106, ErrorString: "boom"},
					{Name: "k8s/ns/other-0", ErrorCode: 106, ErrorString: "boom"},
					{Name: "k8s/other/rs-0", ErrorCode: 106, ErrorString: "boom"},
				}}, nil
			}
			core, logs := observer.New(zap.WarnLevel)
			controller := &ReconcileCommonController{agentErrorsThrottle: util.NewThrottle(time.Hour)}

			for _, call := range tt.calls {
				controller.logAgentErrors(context.Background(), &metav1.ObjectMeta{Namespace: call.Namespace, Name: call.Name}, conn, zap.New(core).Sugar())
			}

			assert.Equal(t, tt.expectedReads, reads)
			assert.Len(t, logs.FilterMessage("MongoDB agent reported an error").All(), tt.expectedLogCount)
		})
	}
}
