package operator

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/create"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
)

type clusterChecks struct {
	t            *testing.T
	namespace    string
	clusterName  string
	clusterIndex int
	kubeClient   client.Client
}

func newClusterChecks(t *testing.T, clusterName string, clusterIndex int, namespace string, kubeClient client.Client) *clusterChecks {
	result := clusterChecks{
		t:            t,
		namespace:    namespace,
		clusterName:  clusterName,
		kubeClient:   kubeClient,
		clusterIndex: clusterIndex,
	}

	return &result
}

func (c *clusterChecks) checkAutomationConfigSecret(ctx context.Context, secretName string) {
	sec := corev1.Secret{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, secretName), &sec)
	assert.NoError(c.t, err, "clusterName: %s", c.clusterName)
	assert.Contains(c.t, sec.Data, automationconfig.ConfigKey, "clusterName: %s", c.clusterName)
}

func (c *clusterChecks) checkAgentAPIKeySecret(ctx context.Context, projectID string) string {
	sec := corev1.Secret{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, agentAPIKeySecretName(projectID)), &sec)
	require.NoError(c.t, err, "clusterName: %s", c.clusterName)
	require.Contains(c.t, sec.Data, util.OmAgentApiKey, "clusterName: %s", c.clusterName)
	return string(sec.Data[util.OmAgentApiKey])
}

func (c *clusterChecks) checkSecretNotFound(ctx context.Context, secretName string) {
	sec := corev1.Secret{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, secretName), &sec)
	assert.Error(c.t, err, "clusterName: %s", c.clusterName)
	assert.True(c.t, apiErrors.IsNotFound(err))
}

func (c *clusterChecks) checkConfigMapNotFound(ctx context.Context, configMapName string) {
	cm := corev1.ConfigMap{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, configMapName), &cm)
	assert.Error(c.t, err, "clusterName: %s", c.clusterName)
	assert.True(c.t, apiErrors.IsNotFound(err))
}

func (c *clusterChecks) checkPEMSecret(ctx context.Context, secretName string, pemHash string) {
	sec := corev1.Secret{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, secretName), &sec)
	assert.NoError(c.t, err, "clusterName: %s", c.clusterName)
	assert.Contains(c.t, sec.Data, pemHash, "clusterName: %s", c.clusterName)
}

func (c *clusterChecks) checkAutomationConfigConfigMap(ctx context.Context, configMapName string) {
	cm := corev1.ConfigMap{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, configMapName), &cm)
	assert.NoError(c.t, err, "clusterName: %s", c.clusterName)
	assert.Contains(c.t, cm.Data, appDBACConfigMapVersionField, "clusterName: %s", c.clusterName)
}

func (c *clusterChecks) checkTLSCAConfigMap(ctx context.Context, configMapName string) {
	cm := corev1.ConfigMap{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, configMapName), &cm)
	assert.NoError(c.t, err, "clusterName: %s", c.clusterName)
	assert.Contains(c.t, cm.Data, "ca-pem", "clusterName: %s", c.clusterName)
}

func (c *clusterChecks) checkProjectIDConfigMap(ctx context.Context, configMapName string) string {
	cm := corev1.ConfigMap{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, configMapName), &cm)
	require.NoError(c.t, err, "clusterName: %s", c.clusterName)
	require.Contains(c.t, cm.Data, util.AppDbProjectIdKey, "clusterName: %s", c.clusterName)
	return cm.Data[util.AppDbProjectIdKey]
}

func (c *clusterChecks) checkPerPodServices(ctx context.Context, statefulSetName string, expectedMembers int) {
	for podIdx := range expectedMembers {
		svc := corev1.Service{}
		serviceName := fmt.Sprintf("%s-%d-svc", statefulSetName, podIdx)
		err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, serviceName), &svc)
		require.NoError(c.t, err, "clusterName: %s", c.clusterName)

		assert.Equal(c.t, map[string]string{
			util.OperatorLabelName:         util.OperatorLabelValue,
			appsv1.StatefulSetPodNameLabel: fmt.Sprintf("%s-%d", statefulSetName, podIdx),
		},
			svc.Spec.Selector)
	}
}

func (c *clusterChecks) checkPerPodServicesDontExist(ctx context.Context, statefulSetName string, expectedMembers int) {
	for podIdx := range expectedMembers {
		svc := corev1.Service{}
		serviceName := fmt.Sprintf("%s-%d-svc", statefulSetName, podIdx)
		err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, serviceName), &svc)
		require.True(c.t, apiErrors.IsNotFound(err))
	}
}

func (c *clusterChecks) checkExternalServices(ctx context.Context, statefulSetName string, expectedMembers int) {
	for podIdx := range expectedMembers {
		svc := corev1.Service{}
		serviceName := fmt.Sprintf("%s-%d-svc-external", statefulSetName, podIdx)
		err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, serviceName), &svc)
		require.NoError(c.t, err, "clusterName: %s", c.clusterName)
		assert.Subset(c.t, svc.Spec.Selector, map[string]string{
			util.OperatorLabelName:         util.OperatorLabelValue,
			appsv1.StatefulSetPodNameLabel: fmt.Sprintf("%s-%d", statefulSetName, podIdx),
		})
	}
}

func (c *clusterChecks) checkExternalServicesDontExist(ctx context.Context, statefulSetName string, expectedMembers int) {
	for podIdx := range expectedMembers {
		svc := corev1.Service{}
		serviceName := fmt.Sprintf("%s-%d-svc-external", statefulSetName, podIdx)
		err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, serviceName), &svc)
		require.True(c.t, apiErrors.IsNotFound(err))
	}
}

func (c *clusterChecks) checkInternalServices(ctx context.Context, statefulSetName string) {
	svc := corev1.Service{}
	// the statefulSetName already contains the clusterNumber
	serviceName := fmt.Sprintf("%s-svc", statefulSetName)
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, serviceName), &svc)
	require.NoError(c.t, err, "clusterName: %s", c.clusterName)

	assert.Equal(c.t, map[string]string{
		util.OperatorLabelName: util.OperatorLabelValue,
		"app":                  serviceName,
	},
		svc.Spec.Selector)
}

func (c *clusterChecks) checkServiceExists(ctx context.Context, serviceName string) {
	svc := corev1.Service{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, serviceName), &svc)
	require.NoError(c.t, err, "clusterName: %s", c.clusterName)
}

func (c *clusterChecks) checkInternalServiceAnnotations(ctx context.Context, statefulSetName string, expectedMembers int, expectedAnnotations map[string]string) {
	for podIdx := range expectedMembers {
		svc := corev1.Service{}
		serviceName := fmt.Sprintf("%s-%d-svc", statefulSetName, podIdx)
		err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, serviceName), &svc)
		require.NoError(c.t, err, "clusterName: %s", c.clusterName)
		assert.Equal(c.t, expectedAnnotations, svc.Annotations, "clusterName: %s serviceName: %s", c.clusterName, serviceName)
	}
}

func (c *clusterChecks) checkServiceAnnotations(ctx context.Context, statefulSetName string, expectedMembers int, sc *mdbv1.MongoDB, clusterName string, clusterIdx int, externalDomain string) {
	for podIdx := range expectedMembers {
		svc := corev1.Service{}
		serviceName := fmt.Sprintf("%s-%d-svc-external", statefulSetName, podIdx)
		err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, serviceName), &svc)
		require.NoError(c.t, err, "clusterName: %s", c.clusterName)
		podName := fmt.Sprintf("%s-%d", statefulSetName, podIdx)

		useExternalDomain := sc.Spec.GetExternalDomain() != nil
		if !useExternalDomain {
			if strings.HasSuffix(statefulSetName, "-mongos") {
				useExternalDomain = sc.Spec.MongosSpec.ClusterSpecList.GetExternalDomainForMemberCluster(clusterName) != nil
			} else if strings.HasSuffix(statefulSetName, "-config") {
				useExternalDomain = sc.Spec.ConfigSrvSpec.ClusterSpecList.GetExternalDomainForMemberCluster(clusterName) != nil
			} else {
				useExternalDomain = sc.Spec.ShardSpec.ClusterSpecList.GetExternalDomainForMemberCluster(clusterName) != nil
			}
		}

		expectedAnnotations := map[string]string{
			create.PlaceholderPodIndex:            fmt.Sprintf("%d", podIdx),
			create.PlaceholderNamespace:           sc.Namespace,
			create.PlaceholderResourceName:        sc.Name,
			create.PlaceholderStatefulSetName:     statefulSetName,
			create.PlaceholderPodName:             podName,
			create.PlaceholderExternalServiceName: fmt.Sprintf("%s-svc-external", podName),
		}
		if sc.Spec.IsMultiCluster() {
			expectedAnnotations[create.PlaceholderClusterName] = clusterName
			expectedAnnotations[create.PlaceholderClusterIndex] = fmt.Sprintf("%d", clusterIdx)
		}
		if strings.HasSuffix(statefulSetName, "-mongos") {
			expectedAnnotations[create.PlaceholderMongosProcessDomain] = externalDomain
			if useExternalDomain {
				expectedAnnotations[create.PlaceholderMongosProcessFQDN] = fmt.Sprintf("%s.%s", podName, externalDomain)
			} else {
				expectedAnnotations[create.PlaceholderMongosProcessFQDN] = fmt.Sprintf("%s-svc.%s", podName, externalDomain)
			}
		} else {
			expectedAnnotations[create.PlaceholderMongodProcessDomain] = externalDomain
			if useExternalDomain {
				expectedAnnotations[create.PlaceholderMongodProcessFQDN] = fmt.Sprintf("%s.%s", podName, externalDomain)
			} else {
				expectedAnnotations[create.PlaceholderMongodProcessFQDN] = fmt.Sprintf("%s-svc.%s", podName, externalDomain)
			}

		}
		assert.Equal(c.t, expectedAnnotations, svc.Annotations)
	}
}

func (c *clusterChecks) checkStatefulSet(ctx context.Context, statefulSetName string, expectedMembers int) {
	sts := appsv1.StatefulSet{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, statefulSetName), &sts)
	require.NoError(c.t, err, "clusterName: %s stsName: %s", c.clusterName, statefulSetName)
	require.Equal(c.t, expectedMembers, int(*sts.Spec.Replicas))
	require.Equal(c.t, statefulSetName, sts.Name)
}

func (c *clusterChecks) checkStatefulSetDoesNotExist(ctx context.Context, statefulSetName string) {
	sts := appsv1.StatefulSet{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, statefulSetName), &sts)
	require.True(c.t, apiErrors.IsNotFound(err))
}

func (c *clusterChecks) checkAgentCertsSecret(ctx context.Context, certificatesSecretsPrefix string, resourceName string) {
	sec := corev1.Secret{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, fmt.Sprintf("%s-%s-%s-pem", certificatesSecretsPrefix, resourceName, util.AgentSecretName)), &sec)
	require.NoError(c.t, err, "clusterName: %s", c.clusterName)
	require.Contains(c.t, sec.Data, util.LatestHashSecretKey, "clusterName: %s", c.clusterName)
	require.Contains(c.t, sec.Data, string(sec.Data[util.LatestHashSecretKey]), "clusterName: %s", c.clusterName)
}

func (c *clusterChecks) checkMongosCertsSecret(ctx context.Context, certificatesSecretsPrefix string, resourceName string, shouldExist bool) {
	sec := corev1.Secret{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, fmt.Sprintf("%s-%s-%s-pem", certificatesSecretsPrefix, resourceName, "mongos-cert")), &sec)
	c.assertErrNotFound(err, shouldExist)
}

func (c *clusterChecks) checkConfigSrvCertsSecret(ctx context.Context, certificatesSecretsPrefix string, resourceName string, shouldExist bool) {
	sec := corev1.Secret{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, fmt.Sprintf("%s-%s-%s-pem", certificatesSecretsPrefix, resourceName, "config-cert")), &sec)
	c.assertErrNotFound(err, shouldExist)
}

func (c *clusterChecks) checkInternalClusterCertSecret(ctx context.Context, certificatesSecretsPrefix string, resourceName string, shardIdx int, shouldExist bool) {
	sec := corev1.Secret{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, fmt.Sprintf("%s-%s-%d-%s-pem", certificatesSecretsPrefix, resourceName, shardIdx, util.ClusterFileName)), &sec)
	c.assertErrNotFound(err, shouldExist)
}

func (c *clusterChecks) checkMemberCertSecret(ctx context.Context, certificatesSecretsPrefix string, resourceName string, shardIdx int, shouldExist bool) {
	sec := corev1.Secret{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, fmt.Sprintf("%s-%s-%d-cert-pem", certificatesSecretsPrefix, resourceName, shardIdx)), &sec)
	c.assertErrNotFound(err, shouldExist)
}

func (c *clusterChecks) assertErrNotFound(err error, shouldExist bool) {
	if shouldExist {
		require.NoError(c.t, err, "clusterName: %s", c.clusterName)
	} else {
		require.Error(c.t, err, "clusterName: %s", c.clusterName)
		require.True(c.t, apiErrors.IsNotFound(err))
	}
}

func (c *clusterChecks) checkMMSCAConfigMap(ctx context.Context, configMapName string) {
	cm := corev1.ConfigMap{}
	err := c.kubeClient.Get(ctx, kube.ObjectKey(c.namespace, configMapName), &cm)
	assert.NoError(c.t, err, "clusterName: %s", c.clusterName)
	assert.Contains(c.t, cm.Data, util.CaCertMMS, "clusterName: %s", c.clusterName)
}

// checkAgentHostnames expands each pod's $(MDB_POD_NAME)-based agent hostname and compares it with the
// hostname the operator registers for that pod.
func (c *clusterChecks) checkAgentHostnames(ctx context.Context, expectedPodNameToHostnameMap map[string]string) {
	stsList := appsv1.StatefulSetList{}
	require.NoError(c.t, c.kubeClient.List(ctx, &stsList, client.InNamespace(c.namespace)), "clusterName: %s", c.clusterName)
	checked := 0
	for _, sts := range stsList.Items {
		agent := construct.AgentContainer(sts)
		require.NotNil(c.t, agent, "clusterName: %s, sts: %s", c.clusterName, sts.Name)
		hostname := env.ToMap(agent.Env...)["MONGODB_AGENT_OVERRIDE_LOCAL_HOST"]
		for i := range int(*sts.Spec.Replicas) {
			podName := fmt.Sprintf("%s-%d", sts.Name, i)
			expected, ok := expectedPodNameToHostnameMap[podName]
			require.True(c.t, ok, "clusterName: %s, no expected hostname for pod %s", c.clusterName, podName)
			assert.Equal(c.t, expected, strings.ReplaceAll(hostname, "$("+construct.PodNameEnv+")", podName), "clusterName: %s", c.clusterName)
			checked++
		}
	}
	assert.Positive(c.t, checked, "clusterName: %s", c.clusterName)
}
