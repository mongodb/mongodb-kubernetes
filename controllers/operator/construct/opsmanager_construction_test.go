package construct

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	certspkg "github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/secrets"
	"github.com/mongodb/mongodb-kubernetes/pkg/handler"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/container"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/podtemplatespec"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
)

func init() {
	logger, _ := zap.NewDevelopment()
	zap.ReplaceGlobals(logger)
}

func Test_buildOpsManagerAndBackupInitContainer(t *testing.T) {
	modification := buildOpsManagerAndBackupInitContainer("test-registry:latest")
	containerObj := &corev1.Container{}
	modification(containerObj)
	expectedVolumeMounts := []corev1.VolumeMount{{
		Name:      "ops-manager-scripts",
		MountPath: "/opt/scripts",
		ReadOnly:  false,
	}}
	expectedContainer := &corev1.Container{
		Name:         util.InitOpsManagerContainerName,
		Image:        "test-registry:latest",
		VolumeMounts: expectedVolumeMounts,
		SecurityContext: &corev1.SecurityContext{
			ReadOnlyRootFilesystem:   new(true),
			AllowPrivilegeEscalation: new(false),
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
			},
		},
	}
	assert.Equal(t, expectedContainer, containerObj)
}

func TestBuildJvmParamsEnvVars_FromCustomContainerResource(t *testing.T) {
	ctx := context.Background()
	om := omv1.NewOpsManagerBuilderDefault().
		AddConfiguration(util.MmsCentralUrlPropKey, "http://om-svc").
		AddConfiguration("mms.adminEmailAddr", "cloud-manager-support@mongodb.com").
		Build()
	om.Spec.JVMParams = []string{"-DFakeOptionEnabled"}

	omSts, err := createOpsManagerStatefulset(ctx, om)
	assert.NoError(t, err)
	template := omSts.Spec.Template

	unsetQuantity := *resource.NewQuantity(0, resource.BinarySI)

	template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = *resource.NewQuantity(268435456, resource.BinarySI)
	template.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = unsetQuantity
	envVarLimitsOnly, err := buildJvmParamsEnvVars(om.Spec, util.OpsManagerContainerName, template)
	assert.NoError(t, err)

	template.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = *resource.NewQuantity(218435456, resource.BinarySI)
	envVarLimitsAndReqs, err := buildJvmParamsEnvVars(om.Spec, util.OpsManagerContainerName, template)
	assert.NoError(t, err)

	template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = unsetQuantity
	envVarReqsOnly, err := buildJvmParamsEnvVars(om.Spec, util.OpsManagerContainerName, template)
	assert.NoError(t, err)

	template.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = unsetQuantity
	envVarsNoLimitsOrReqs, err := buildJvmParamsEnvVars(om.Spec, util.OpsManagerContainerName, template)
	assert.NoError(t, err)

	// if only memory requests are configured, xms and xmx should be 90% of mem request
	assert.Equal(t, "-DFakeOptionEnabled -Xmx187m -Xms187m", envVarReqsOnly[0].Value)
	// both are configured, xms should be 90% of mem request, and xmx 90% of mem limit
	assert.Equal(t, "-DFakeOptionEnabled -Xmx230m -Xms187m", envVarLimitsAndReqs[0].Value)
	// if only memory limits are configured, xms and xmx should be 90% of mem limits
	assert.Equal(t, "-DFakeOptionEnabled -Xmx230m -Xms230m", envVarLimitsOnly[0].Value)
	// if neither is configured, xms/xmx params should not be added to JVM params, keeping OM defaults
	assert.Equal(t, "-DFakeOptionEnabled", envVarsNoLimitsOrReqs[0].Value)
}

func createOpsManagerStatefulset(ctx context.Context, om *omv1.MongoDBOpsManager, additionalOpts ...func(*OpsManagerStatefulSetOptions)) (appsv1.StatefulSet, error) {
	return createOpsManagerStatefulsetWithObjects(ctx, om, nil, additionalOpts...)
}

// createOpsManagerStatefulsetWithObjects is createOpsManagerStatefulset with additional objects
// seeded into the fake client, for cases where construction reads existing resources.
func createOpsManagerStatefulsetWithObjects(ctx context.Context, om *omv1.MongoDBOpsManager, objects []client.Object, additionalOpts ...func(*OpsManagerStatefulSetOptions)) (appsv1.StatefulSet, error) {
	kubeClient, _ := mock.NewDefaultFakeClient(objects...)
	secretsClient := secrets.SecretClient{
		VaultClient: &vault.VaultClient{},
		KubeClient:  kubeClient,
	}

	omSts, err := OpsManagerStatefulSet(ctx, secretsClient, om, multicluster.GetLegacyCentralMemberCluster(om.Spec.Replicas, 0, kubeClient, secretsClient), zap.S(), additionalOpts...)
	return omSts, err
}

// TestOpsManagerStatefulSet_MultiClusterIdentity verifies that in multi-cluster mode the
// OpsManager StatefulSet carries no ownerReference and does carry MongoDBMultiResourceAnnotation.
// The CR lives only in the central cluster; a cross-cluster ownerReference causes the Kubernetes
// garbage collector to delete the StatefulSet in each member cluster as an orphan. The annotation
// lets member-cluster watches map the StatefulSet back to its parent MongoDBOpsManager CR.
// In single-cluster mode the ownerReference must be present so GC can clean up after deletion.
func TestOpsManagerStatefulSet_MultiClusterIdentity(t *testing.T) {
	ctx := context.Background()
	clusterSpecList := []omv1.ClusterSpecOMItem{
		{ClusterName: "cluster-a", Members: 1},
		{ClusterName: "cluster-b", Members: 1},
	}

	t.Run("multi-cluster mode: no ownerReferences on StatefulSet", func(t *testing.T) {
		om := omv1.NewOpsManagerBuilderDefault().
			SetOpsManagerTopology(omv1.ClusterTopologyMultiCluster).
			SetOpsManagerClusterSpecList(clusterSpecList).
			Build()

		sts, err := createOpsManagerStatefulset(ctx, om)
		assert.NoError(t, err)
		assert.Empty(t, sts.OwnerReferences,
			"OpsManager StatefulSet in a remote member cluster must not carry an ownerReference pointing to the central-cluster CR")
		assert.Equal(t, om.Name, sts.Annotations[handler.MongoDBMultiResourceAnnotation],
			"OpsManager StatefulSet must carry MongoDBMultiResourceAnnotation so watch predicates can map it back to its parent CR")
	})

	t.Run("single-cluster mode: ownerReference set on StatefulSet", func(t *testing.T) {
		om := omv1.NewOpsManagerBuilderDefault().Build()

		sts, err := createOpsManagerStatefulset(ctx, om)
		assert.NoError(t, err)
		assert.Len(t, sts.OwnerReferences, 1,
			"OpsManager StatefulSet in single-cluster mode must carry an ownerReference so Kubernetes GC can clean it up")
		assert.Empty(t, sts.Annotations[handler.MongoDBMultiResourceAnnotation],
			"OpsManager StatefulSet in single-cluster mode must not carry MongoDBMultiResourceAnnotation")
	})
}

func TestBuildJvmParamsEnvVars_FromDefaultPodSpec(t *testing.T) {
	ctx := context.Background()
	om := omv1.NewOpsManagerBuilderDefault().
		AddConfiguration(util.MmsCentralUrlPropKey, "http://om-svc").
		AddConfiguration("mms.adminEmailAddr", "cloud-manager-support@mongodb.com").
		Build()

	client, _ := mock.NewDefaultFakeClient()
	secretsClient := secrets.SecretClient{
		VaultClient: &vault.VaultClient{},
		KubeClient:  client,
	}

	omSts, err := OpsManagerStatefulSet(ctx, secretsClient, om, multicluster.GetLegacyCentralMemberCluster(om.Spec.Replicas, 0, client, secretsClient), zap.S())
	assert.NoError(t, err)
	template := omSts.Spec.Template

	envVar, err := buildJvmParamsEnvVars(om.Spec, util.OpsManagerContainerName, template)
	assert.NoError(t, err)
	// xmx and xms based calculated from  default container memory, requests.mem=limits.mem=5GB
	assert.Equal(t, "CUSTOM_JAVA_MMS_UI_OPTS", envVar[0].Name)
	assert.Equal(t, "-Xmx4291m -Xms4291m", envVar[0].Value)

	assert.Equal(t, "CUSTOM_JAVA_DAEMON_OPTS", envVar[1].Name)
	assert.Equal(t, "-Xmx4291m -Xms4291m -DDAEMON.DEBUG.PORT=8090", envVar[1].Value)
}

func TestBuildOpsManagerStatefulSet(t *testing.T) {
	ctx := context.Background()
	t.Run("Env Vars Sorted", func(t *testing.T) {
		om := omv1.NewOpsManagerBuilderDefault().
			AddConfiguration(util.MmsCentralUrlPropKey, "http://om-svc").
			AddConfiguration("mms.adminEmailAddr", "cloud-manager-support@mongodb.com").
			Build()

		sts, err := createOpsManagerStatefulset(ctx, om)

		assert.NoError(t, err)

		// env vars are in sorted order
		expectedVars := []corev1.EnvVar{
			{Name: "ENABLE_IRP", Value: "true"},
			{Name: "OM_PROP_mms_adminEmailAddr", Value: "cloud-manager-support@mongodb.com"},
			{Name: "OM_PROP_mms_centralUrl", Value: "http://om-svc"},
			{Name: "CUSTOM_JAVA_MMS_UI_OPTS", Value: "-Xmx4291m -Xms4291m"},
			{Name: "CUSTOM_JAVA_DAEMON_OPTS", Value: "-Xmx4291m -Xms4291m -DDAEMON.DEBUG.PORT=8090"},
		}
		env := sts.Spec.Template.Spec.Containers[0].Env
		assert.Equal(t, expectedVars, env)
	})
	t.Run("JVM params applied after StatefulSet merge", func(t *testing.T) {
		requirements := corev1.ResourceRequirements{
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("6G")},
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("400M")},
		}

		statefulSet := statefulset.New(
			statefulset.WithPodSpecTemplate(
				podtemplatespec.Apply(
					podtemplatespec.WithContainer(util.OpsManagerContainerName,
						container.Apply(
							container.WithName(util.OpsManagerContainerName),
							container.WithResourceRequirements(requirements),
						),
					),
				),
			),
		)

		om := omv1.NewOpsManagerBuilderDefault().
			SetStatefulSetSpec(statefulSet.Spec).
			Build()

		sts, err := createOpsManagerStatefulset(ctx, om)
		assert.NoError(t, err)
		expectedVars := []corev1.EnvVar{
			{Name: "ENABLE_IRP", Value: "true"},
			{Name: "CUSTOM_JAVA_MMS_UI_OPTS", Value: "-Xmx5149m -Xms343m"},
			{Name: "CUSTOM_JAVA_DAEMON_OPTS", Value: "-Xmx5149m -Xms343m -DDAEMON.DEBUG.PORT=8090"},
		}
		env := sts.Spec.Template.Spec.Containers[0].Env
		assert.Equal(t, expectedVars, env)
	})
}

func Test_buildOpsManagerStatefulSet(t *testing.T) {
	ctx := context.Background()
	sts, err := createOpsManagerStatefulset(ctx, omv1.NewOpsManagerBuilderDefault().SetName("test-om").Build())
	assert.NoError(t, err)
	assert.Equal(t, "test-om", sts.Name)
	assert.Equal(t, util.OpsManagerContainerName, sts.Spec.Template.Spec.Containers[0].Name)
	assert.Equal(t, []string{"/opt/scripts/docker-entry-point.sh"},
		sts.Spec.Template.Spec.Containers[0].Command)
}

func Test_buildOpsManagerStatefulSet_Secrets(t *testing.T) {
	ctx := context.Background()
	opsManager := omv1.NewOpsManagerBuilderDefault().SetName("test-om").Build()
	sts, err := createOpsManagerStatefulset(ctx, opsManager)
	assert.NoError(t, err)

	expectedSecretVolumeNames := []string{"test-om-gen-key", opsManager.AppDBMongoConnectionStringSecretName()}
	var actualSecretVolumeNames []string
	for _, v := range sts.Spec.Template.Spec.Volumes {
		if v.Secret != nil {
			actualSecretVolumeNames = append(actualSecretVolumeNames, v.Secret.SecretName)
		}
	}

	assert.Equal(t, expectedSecretVolumeNames, actualSecretVolumeNames)
}

// TestOpsManagerPodTemplate_MergePodTemplate checks the custom pod template provided by the user.
// It's supposed to override the values produced by the Operator and leave everything else as is
func TestOpsManagerPodTemplate_MergePodTemplate(t *testing.T) {
	ctx := context.Background()
	expectedAnnotations := map[string]string{"customKey": "customVal", "connectionStringHash": ""}
	expectedTolerations := []corev1.Toleration{{Key: "dedicated", Value: "database"}}
	newContainer := corev1.Container{
		Name:  "my-custom-container",
		Image: "my-custom-image",
	}

	podTemplateSpec := podtemplatespec.New(
		podtemplatespec.WithAnnotations(expectedAnnotations),
		podtemplatespec.WithServiceAccount("test-account"),
		podtemplatespec.WithTolerations(expectedTolerations),
		podtemplatespec.WithContainer("my-custom-container",
			container.Apply(
				container.WithName("my-custom-container"),
				container.WithImage("my-custom-image"),
			)),
	)

	om := omv1.NewOpsManagerBuilderDefault().Build()

	omSts, err := createOpsManagerStatefulset(ctx, om)
	assert.NoError(t, err)
	template := omSts.Spec.Template

	originalLabels := template.Labels

	operatorSts := appsv1.StatefulSet{
		Spec: appsv1.StatefulSetSpec{
			Template: template,
		},
	}

	mergedSpec := merge.StatefulSetSpecs(operatorSts.Spec, appsv1.StatefulSetSpec{
		Template: podTemplateSpec,
	})

	template = mergedSpec.Template
	// Service account gets overriden by custom pod template
	assert.Equal(t, "test-account", template.Spec.ServiceAccountName)
	assert.Equal(t, expectedAnnotations, template.Annotations)
	assert.Equal(t, expectedTolerations, template.Spec.Tolerations)
	assert.Len(t, template.Spec.Containers, 2)
	assert.Equal(t, newContainer, template.Spec.Containers[1])

	// Some validation that the Operator-made config hasn't suffered
	assert.Equal(t, originalLabels, template.Labels)
	assert.NotNil(t, template.Spec.SecurityContext)
	assert.Equal(t, new(int64(util.FsGroup)), template.Spec.SecurityContext.FSGroup)
	assert.Equal(t, util.OpsManagerContainerName, template.Spec.Containers[0].Name)
}

// TestOpsManagerPodTemplate_PodSpec verifies that StatefulSetSpec is applied correctly to OpsManager/Backup pod template.
func TestOpsManagerPodTemplate_PodSpec(t *testing.T) {
	ctx := context.Background()
	omSts, err := createOpsManagerStatefulset(ctx, omv1.NewOpsManagerBuilderDefault().Build())
	assert.NoError(t, err)

	resourceLimits := buildSafeResourceList("1.0", "500M")
	resourceRequests := buildSafeResourceList("0.5", "400M")
	nodeAffinity := defaultNodeAffinity()
	podAffinity := defaultPodAffinity()

	stsSpecOverride := appsv1.StatefulSetSpec{
		Template: podtemplatespec.New(
			podtemplatespec.WithAffinity(omSts.Name, PodAntiAffinityLabelKey, 100),
			podtemplatespec.WithPodAffinity(&podAffinity),
			podtemplatespec.WithNodeAffinity(&nodeAffinity),
			podtemplatespec.WithTopologyKey("rack", 0),
			podtemplatespec.WithContainer(util.OpsManagerContainerName,
				container.Apply(
					container.WithName(util.OpsManagerContainerName),
					container.WithResourceRequirements(corev1.ResourceRequirements{
						Limits:   resourceLimits,
						Requests: resourceRequests,
					}),
				),
			),
		),
	}
	mergedSpec := merge.StatefulSetSpecs(omSts.Spec, stsSpecOverride)
	assert.NoError(t, err)

	spec := mergedSpec.Template.Spec
	assert.Equal(t, defaultNodeAffinity(), *spec.Affinity.NodeAffinity)
	assert.Equal(t, defaultPodAffinity(), *spec.Affinity.PodAffinity)
	assert.Len(t, spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution, 1)
	// the pod anti affinity term was overridden
	term := spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution[0]
	assert.Equal(t, "rack", term.PodAffinityTerm.TopologyKey)

	req := spec.Containers[0].Resources.Limits
	assert.Len(t, req, 2)
	cpu := req[corev1.ResourceCPU]
	memory := req[corev1.ResourceMemory]
	assert.Equal(t, "1", (&cpu).String())
	assert.Equal(t, int64(500000000), (&memory).Value())

	req = spec.Containers[0].Resources.Requests
	assert.Len(t, req, 2)
	cpu = req[corev1.ResourceCPU]
	memory = req[corev1.ResourceMemory]
	assert.Equal(t, "500m", (&cpu).String())
	assert.Equal(t, int64(400000000), (&memory).Value())
}

// TestOpsManagerPodTemplate_SecurityContext verifies that security context is created correctly
// in OpsManager/BackupDaemon podTemplate. It's not built if 'MANAGED_SECURITY_CONTEXT' env var
// is set to 'true'
func TestOpsManagerPodTemplate_SecurityContext(t *testing.T) {
	ctx := context.Background()
	defer mock.InitDefaultEnvVariables()

	omSts, err := createOpsManagerStatefulset(ctx, omv1.NewOpsManagerBuilderDefault().Build())
	assert.NoError(t, err)

	podSpecTemplate := omSts.Spec.Template
	spec := podSpecTemplate.Spec
	assert.Len(t, spec.InitContainers, 1)
	assert.Equal(t, spec.InitContainers[0].Name, "mongodb-kubernetes-init-ops-manager")
	assert.NotNil(t, spec.SecurityContext)
	assert.Equal(t, new(int64(util.FsGroup)), spec.SecurityContext.FSGroup)

	t.Setenv(util.ManagedSecurityContextEnv, "true")

	omSts, err = createOpsManagerStatefulset(ctx, omv1.NewOpsManagerBuilderDefault().Build())
	assert.NoError(t, err)
	podSpecTemplate = omSts.Spec.Template
	assert.Nil(t, podSpecTemplate.Spec.SecurityContext)
}

func TestOpsManagerPodTemplate_TerminationTimeout(t *testing.T) {
	ctx := context.Background()
	omSts, err := createOpsManagerStatefulset(ctx, omv1.NewOpsManagerBuilderDefault().Build())
	assert.NoError(t, err)
	podSpecTemplate := omSts.Spec.Template
	assert.Equal(t, int64(300), *podSpecTemplate.Spec.TerminationGracePeriodSeconds)
}

func TestOpsManagerPodTemplate_ImagePullPolicy(t *testing.T) {
	ctx := context.Background()
	defer mock.InitDefaultEnvVariables()

	omSts, err := createOpsManagerStatefulset(ctx, omv1.NewOpsManagerBuilderDefault().Build())
	assert.NoError(t, err)

	podSpecTemplate := omSts.Spec.Template
	spec := podSpecTemplate.Spec

	assert.Nil(t, spec.ImagePullSecrets)

	t.Setenv(util.ImagePullSecrets, "my-cool-secret")
	omSts, err = createOpsManagerStatefulset(ctx, omv1.NewOpsManagerBuilderDefault().Build())
	assert.NoError(t, err)
	podSpecTemplate = omSts.Spec.Template
	spec = podSpecTemplate.Spec

	assert.NotNil(t, spec.ImagePullSecrets)
	assert.Equal(t, spec.ImagePullSecrets[0].Name, "my-cool-secret")

	omSts, err = createOpsManagerStatefulset(ctx, omv1.NewOpsManagerBuilderDefault().Build(), func(opts *OpsManagerStatefulSetOptions) {
		opts.StatefulSetSpecOverride = &appsv1.StatefulSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					ImagePullSecrets: []corev1.LocalObjectReference{{Name: "user-secret"}},
				},
			},
		}
	})
	require.NoError(t, err)
	assert.Equal(t, []corev1.LocalObjectReference{{Name: "user-secret"}}, omSts.Spec.Template.Spec.ImagePullSecrets)
}

// TestOpsManagerPodTemplate_Container verifies the default OM container built by 'opsManagerPodTemplate' method
func TestOpsManagerPodTemplate_Container(t *testing.T) {
	const opsManagerImage = "quay.io/mongodb/mongodb-enterprise-ops-manager:4.2.0"

	ctx := context.Background()
	om := omv1.NewOpsManagerBuilderDefault().SetVersion("4.2.0").Build()
	sts, err := createOpsManagerStatefulset(ctx, om, WithOpsManagerImage(opsManagerImage))
	assert.NoError(t, err)
	template := sts.Spec.Template

	assert.Len(t, template.Spec.Containers, 1)
	containerObj := template.Spec.Containers[0]
	assert.Equal(t, util.OpsManagerContainerName, containerObj.Name)
	// TODO change when we stop using versioning
	assert.Equal(t, opsManagerImage, containerObj.Image)
	assert.Equal(t, corev1.PullNever, containerObj.ImagePullPolicy)

	assert.Equal(t, int32(util.OpsManagerDefaultPortHTTP), containerObj.Ports[0].ContainerPort)
	assert.Equal(t, "/monitor/health", containerObj.ReadinessProbe.HTTPGet.Path)
	assert.Equal(t, int32(8080), containerObj.ReadinessProbe.HTTPGet.Port.IntVal)
	assert.Equal(t, "/monitor/health", containerObj.LivenessProbe.HTTPGet.Path)
	assert.Equal(t, int32(8080), containerObj.LivenessProbe.HTTPGet.Port.IntVal)
	assert.Equal(t, "/monitor/health", containerObj.StartupProbe.HTTPGet.Path)
	assert.Equal(t, int32(8080), containerObj.StartupProbe.HTTPGet.Port.IntVal)

	assert.Equal(t, []string{"/opt/scripts/docker-entry-point.sh"}, containerObj.Command)
	assert.Equal(t, []string{"/bin/sh", "-c", "/mongodb-ops-manager/bin/mongodb-mms stop_mms"},
		containerObj.Lifecycle.PreStop.Exec.Command)
}

func TestOpsManagerPodTemplate_ProbeSchemeAndPort(t *testing.T) {
	tests := []struct {
		name           string
		tlsSecretName  string
		expectedScheme corev1.URIScheme
		expectedPort   int32
	}{
		{
			name:           "no TLS uses http on the plain port",
			tlsSecretName:  "",
			expectedScheme: corev1.URISchemeHTTP,
			expectedPort:   int32(util.OpsManagerDefaultPortHTTP),
		},
		{
			name:           "TLS uses https on the TLS port",
			tlsSecretName:  "om-tls-cert",
			expectedScheme: corev1.URISchemeHTTPS,
			expectedPort:   int32(util.OpsManagerDefaultPortHTTPS),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			builder := omv1.NewOpsManagerBuilderDefault().
				SetName("test-om").
				SetNamespace(mock.TestNamespace)

			var seeded []client.Object
			if tt.tlsSecretName != "" {
				builder = builder.SetTLSConfig(omv1.MongoDBOpsManagerTLS{
					SecretRef: omv1.TLSSecretRef{Name: tt.tlsSecretName},
				})
				// An Opaque secret is enough here: updateHTTPSCertSecret only rewrites the
				// options for kubernetes.io/tls secrets, which is orthogonal to the probes.
				seeded = append(seeded, &corev1.Secret{
					Name: tt.tlsSecretName, Namespace: mock.TestNamespace,
					Type: corev1.SecretTypeOpaque,
				})
			}

			sts, err := createOpsManagerStatefulsetWithObjects(ctx, builder.Build(), seeded)
			require.NoError(t, err)
			require.Len(t, sts.Spec.Template.Spec.Containers, 1)
			containerObj := sts.Spec.Template.Spec.Containers[0]

			for probeName, probe := range map[string]*corev1.Probe{
				"readiness": containerObj.ReadinessProbe,
				"liveness":  containerObj.LivenessProbe,
				"startup":   containerObj.StartupProbe,
			} {
				require.NotNil(t, probe, "%s probe must be set", probeName)
				require.NotNil(t, probe.HTTPGet, "%s probe must use an HTTPGet handler", probeName)
				assert.Equal(t, tt.expectedScheme, probe.HTTPGet.Scheme, "%s probe scheme", probeName)
				assert.Equal(t, tt.expectedPort, probe.HTTPGet.Port.IntVal, "%s probe port", probeName)
				assert.Equal(t, "/monitor/health", probe.HTTPGet.Path, "%s probe path", probeName)
			}
		})
	}
}

func defaultNodeAffinity() corev1.NodeAffinity {
	return corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{
					MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key:    "dc",
						Values: []string{"US-EAST"},
					}},
				},
			},
		},
	}
}

func defaultPodAffinity() corev1.PodAffinity {
	return corev1.PodAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight: 50,
			PodAffinityTerm: corev1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web-server"}},
				TopologyKey:   "rack",
			},
		}},
	}
}

func defaultPodAntiAffinity() corev1.PodAntiAffinity {
	return corev1.PodAntiAffinity{
		PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
			Weight: 77,
			PodAffinityTerm: corev1.PodAffinityTerm{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web-server"}},
				TopologyKey:   "rack",
			},
		}},
	}
}

// buildSafeResourceList returns a ResourceList but should not be called
// with dynamic values. This function ignores errors in the parsing of
// resource.Quantities and as a result, should only be used in tests with
// pre-set valid values.
func buildSafeResourceList(cpu, memory string) corev1.ResourceList {
	res := corev1.ResourceList{}
	if q := ParseQuantityOrZero(cpu); !q.IsZero() {
		res[corev1.ResourceCPU] = q
	}
	if q := ParseQuantityOrZero(memory); !q.IsZero() {
		res[corev1.ResourceMemory] = q
	}
	return res
}

func TestHasVolumeMount(t *testing.T) {
	tests := []struct {
		name      string
		opts      OpsManagerStatefulSetOptions
		mountPath string
		expected  bool
	}{
		{
			name:      "nil StatefulSetSpecOverride returns false",
			opts:      OpsManagerStatefulSetOptions{},
			mountPath: "/tmp",
			expected:  false,
		},
		{
			name: "no matching mount path returns false",
			opts: OpsManagerStatefulSetOptions{
				StatefulSetSpecOverride: &appsv1.StatefulSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name: util.OpsManagerContainerName,
									VolumeMounts: []corev1.VolumeMount{
										{Name: "other-volume", MountPath: "/other"},
									},
								},
							},
						},
					},
				},
			},
			mountPath: "/tmp",
			expected:  false,
		},
		{
			name: "matching /tmp mount path returns true",
			opts: OpsManagerStatefulSetOptions{
				StatefulSetSpecOverride: &appsv1.StatefulSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name: util.OpsManagerContainerName,
									VolumeMounts: []corev1.VolumeMount{
										{Name: "custom-tmp", MountPath: "/tmp"},
									},
								},
							},
						},
					},
				},
			},
			mountPath: "/tmp",
			expected:  true,
		},
		{
			name: "multiple containers with matching mount in second container returns true",
			opts: OpsManagerStatefulSetOptions{
				StatefulSetSpecOverride: &appsv1.StatefulSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name: "sidecar",
									VolumeMounts: []corev1.VolumeMount{
										{Name: "other", MountPath: "/other"},
									},
								},
								{
									Name: util.OpsManagerContainerName,
									VolumeMounts: []corev1.VolumeMount{
										{Name: "custom-tmp", MountPath: "/tmp"},
									},
								},
							},
						},
					},
				},
			},
			mountPath: "/tmp",
			expected:  true,
		},
		{
			name: "empty containers list returns false",
			opts: OpsManagerStatefulSetOptions{
				StatefulSetSpecOverride: &appsv1.StatefulSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{},
						},
					},
				},
			},
			mountPath: "/tmp",
			expected:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := hasVolumeMount(tt.opts, tt.mountPath)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// httpsMigrationTLSSecret builds a kubernetes.io/tls Secret for the HTTPS migration cases. The
// operator concatenates tls.crt and tls.key into the mounted PEM file, so the material has to be a
// real certificate and key.
func httpsMigrationTLSSecret(t *testing.T, name string) *corev1.Secret {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return &corev1.Secret{
		Name: name, Namespace: mock.TestNamespace,
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			"tls.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		},
	}
}

func createOpsManagerStatefulsetWithClient(ctx context.Context, om *omv1.MongoDBOpsManager, kubeClient kubernetesClient.Client) (appsv1.StatefulSet, error) {
	secretsClient := secrets.SecretClient{
		VaultClient: &vault.VaultClient{},
		KubeClient:  kubeClient,
	}
	return OpsManagerStatefulSet(ctx, secretsClient, om, multicluster.GetLegacyCentralMemberCluster(om.Spec.Replicas, 0, kubeClient, secretsClient), zap.S())
}

func opsManagerHTTPSVolume(t *testing.T, sts appsv1.StatefulSet) corev1.Volume {
	t.Helper()
	for _, volume := range sts.Spec.Template.Spec.Volumes {
		if volume.Name == "om-https-certificate" {
			return volume
		}
	}
	t.Fatalf("the Ops Manager StatefulSet has no om-https-certificate volume: %v", sts.Spec.Template.Spec.Volumes)
	return corev1.Volume{}
}

func opsManagerHTTPSPEMPath(t *testing.T, sts appsv1.StatefulSet) string {
	t.Helper()
	for _, container := range sts.Spec.Template.Spec.Containers {
		if container.Name != util.OpsManagerContainerName {
			continue
		}
		for _, env := range container.Env {
			if env.Name == "OM_PROP_mms_https_PEMKeyFile" {
				return env.Value
			}
		}
	}
	t.Fatalf("the Ops Manager container has no OM_PROP_mms_https_PEMKeyFile environment variable")
	return ""
}

// TestOpsManagerHTTPSManagedCertificateMigration pins the coordinated HTTPS rollout: the mounted
// volume and the PEMKeyFile environment must move to the operator-managed PEM Secret and its hash
// key in the same desired StatefulSet, for every legacy form the operator accepts.
func TestOpsManagerHTTPSManagedCertificateMigration(t *testing.T) {
	ctx := context.Background()

	t.Run("legacy tls.secretRef moves to the managed PEM secret and hash", func(t *testing.T) {
		om := omv1.NewOpsManagerBuilderDefault().SetName("https-om").SetNamespace(mock.TestNamespace).Build()
		om.Spec.Security = &omv1.MongoDBOpsManagerSecurity{
			TLS: omv1.MongoDBOpsManagerTLS{SecretRef: omv1.TLSSecretRef{Name: "legacy-om-cert"}, CA: "legacy-om-ca"},
		}
		kubeClient, _ := mock.NewDefaultFakeClient(httpsMigrationTLSSecret(t, "legacy-om-cert"))

		legacySts, err := createOpsManagerStatefulsetWithClient(ctx, om, kubeClient)
		require.NoError(t, err)
		legacyPEM := &corev1.Secret{}
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(mock.TestNamespace, "legacy-om-cert-pem"), legacyPEM))
		legacyHash := string(legacyPEM.Data[util.LatestHashSecretKey])
		require.NotEmpty(t, legacyHash)

		legacyVolume := opsManagerHTTPSVolume(t, legacySts)
		require.NotNil(t, legacyVolume.Secret)
		assert.Equal(t, "legacy-om-cert-pem", legacyVolume.Secret.SecretName)
		assert.Equal(t, util.MmsPemKeyFileDirInContainer+"/"+legacyHash, opsManagerHTTPSPEMPath(t, legacySts))

		// The same resource is migrated in one edit: the Secret reference and CA are dropped and
		// managedCertificate is added. The desired StatefulSet must name the managed resources.
		om.Spec.Security = &omv1.MongoDBOpsManagerSecurity{ManagedCertificate: &omv1.ManagedCertificate{}}
		managed := httpsMigrationTLSSecret(t, om.TLSCertificateSecretName())
		require.NoError(t, kubeClient.Create(ctx, managed))

		managedSts, err := createOpsManagerStatefulsetWithClient(ctx, om, kubeClient)
		require.NoError(t, err)
		managedPEM := &corev1.Secret{}
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(mock.TestNamespace, om.TLSCertificateSecretName()+certspkg.OperatorGeneratedCertSuffix), managedPEM))
		managedHash := string(managedPEM.Data[util.LatestHashSecretKey])
		require.NotEmpty(t, managedHash)
		require.NotEqual(t, legacyHash, managedHash)

		managedVolume := opsManagerHTTPSVolume(t, managedSts)
		require.NotNil(t, managedVolume.Secret)
		assert.Equal(t, "https-om-managed-om-cert-pem", managedVolume.Secret.SecretName)
		assert.Equal(t, util.MmsPemKeyFileDirInContainer+"/"+managedHash, opsManagerHTTPSPEMPath(t, managedSts))
	})

	t.Run("legacy certsSecretPrefix moves to the managed PEM secret and hash", func(t *testing.T) {
		om := omv1.NewOpsManagerBuilderDefault().SetName("https-om").SetNamespace(mock.TestNamespace).Build()
		om.Spec.Security = &omv1.MongoDBOpsManagerSecurity{CertificatesSecretsPrefix: "legacy-prefix"}
		kubeClient, _ := mock.NewDefaultFakeClient(httpsMigrationTLSSecret(t, "legacy-prefix-https-om-cert"))

		legacySts, err := createOpsManagerStatefulsetWithClient(ctx, om, kubeClient)
		require.NoError(t, err)
		legacyVolume := opsManagerHTTPSVolume(t, legacySts)
		require.NotNil(t, legacyVolume.Secret)
		assert.Equal(t, "legacy-prefix-https-om-cert-pem", legacyVolume.Secret.SecretName)
		assert.NotEqual(t, util.MmsPemKeyFileDirInContainer+"/server.pem", opsManagerHTTPSPEMPath(t, legacySts))

		// The prefix form migrates to the same co-ordinated managed mount and environment.
		om.Spec.Security = &omv1.MongoDBOpsManagerSecurity{ManagedCertificate: &omv1.ManagedCertificate{}}
		require.NoError(t, kubeClient.Create(ctx, httpsMigrationTLSSecret(t, om.TLSCertificateSecretName())))

		managedSts, err := createOpsManagerStatefulsetWithClient(ctx, om, kubeClient)
		require.NoError(t, err)
		managedPEM := &corev1.Secret{}
		require.NoError(t, kubeClient.Get(ctx, kube.ObjectKey(mock.TestNamespace, om.TLSCertificateSecretName()+certspkg.OperatorGeneratedCertSuffix), managedPEM))
		managedHash := string(managedPEM.Data[util.LatestHashSecretKey])
		require.NotEmpty(t, managedHash)

		managedVolume := opsManagerHTTPSVolume(t, managedSts)
		require.NotNil(t, managedVolume.Secret)
		assert.Equal(t, "https-om-managed-om-cert-pem", managedVolume.Secret.SecretName)
		assert.Equal(t, util.MmsPemKeyFileDirInContainer+"/"+managedHash, opsManagerHTTPSPEMPath(t, managedSts))
	})

	t.Run("a raw server.pem Secret is mounted under its fixed file name", func(t *testing.T) {
		om := omv1.NewOpsManagerBuilderDefault().SetName("https-om").SetNamespace(mock.TestNamespace).Build()
		om.Spec.Security = &omv1.MongoDBOpsManagerSecurity{
			TLS: omv1.MongoDBOpsManagerTLS{SecretRef: omv1.TLSSecretRef{Name: "legacy-raw-om-cert"}},
		}
		// An Opaque Secret with a concatenated server.pem is the pre-existing form the operator
		// accepts without deriving a hash-keyed PEM Secret.
		rawSecret := &corev1.Secret{
			Name: "legacy-raw-om-cert", Namespace: mock.TestNamespace,
			Data: map[string][]byte{"server.pem": []byte("legacy pem")},
		}
		kubeClient, _ := mock.NewDefaultFakeClient(rawSecret)

		sts, err := createOpsManagerStatefulsetWithClient(ctx, om, kubeClient)
		require.NoError(t, err)
		volume := opsManagerHTTPSVolume(t, sts)
		require.NotNil(t, volume.Secret)
		assert.Equal(t, "legacy-raw-om-cert", volume.Secret.SecretName)
		assert.Equal(t, util.MmsPemKeyFileDirInContainer+"/server.pem", opsManagerHTTPSPEMPath(t, sts))
	})
}

func TestOpsManagerStatefulSet_ServiceAccount(t *testing.T) {
	ctx := context.Background()
	buildWithMemberCluster := func(t *testing.T, memberCluster multicluster.MemberCluster) appsv1.StatefulSet {
		client, _ := mock.NewDefaultFakeClient()
		secretsClient := secrets.SecretClient{
			VaultClient: &vault.VaultClient{},
			KubeClient:  client,
		}
		memberCluster.Client = client
		memberCluster.SecretClient = secretsClient
		sts, err := OpsManagerStatefulSet(ctx, secretsClient, omv1.NewOpsManagerBuilderDefault().Build(), memberCluster, zap.S())
		assert.NoError(t, err)
		return sts
	}

	t.Run("legacy central cluster uses the fixed helm-install service account", func(t *testing.T) {
		sts := buildWithMemberCluster(t, multicluster.MemberCluster{Name: multicluster.LegacyCentralClusterName, Legacy: true, Replicas: 1})
		assert.Equal(t, util.OpsManagerServiceAccount, sts.Spec.Template.Spec.ServiceAccountName)
	})

	t.Run("member cluster uses the fixed member-scoped service account", func(t *testing.T) {
		t.Setenv(util.ImagePullSecrets, "operator-pull-secret")
		sts := buildWithMemberCluster(t, multicluster.MemberCluster{Name: "cluster-a", Legacy: false, Replicas: 1})
		assert.Equal(t, "mck-member-ops-manager", sts.Spec.Template.Spec.ServiceAccountName)
		assert.Equal(t, []corev1.LocalObjectReference{{Name: "operator-pull-secret"}}, sts.Spec.Template.Spec.ImagePullSecrets)
	})
}
