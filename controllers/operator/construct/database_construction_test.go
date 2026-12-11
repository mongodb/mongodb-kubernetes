package construct

import (
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/secrets"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/container"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/tls"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
)

func init() {
	logger, _ := zap.NewDevelopment()
	zap.ReplaceGlobals(logger)
	mock.InitDefaultEnvVariables()
}

func Test_tlsVolumeSource_CAFilePath(t *testing.T) {
	t.Run("custom path uses KeyToPath directory mount", func(t *testing.T) {
		customPath := "/etc/ssl/certs/ca.pem"
		src := &tlsVolumeSource{
			security: &mdbv1.Security{
				TLSConfig: &mdbv1.TLSConfig{
					Enabled:    true,
					CA:         "my-ca-configmap",
					CAFilePath: customPath,
				},
			},
			databaseOpts: DatabaseStatefulSetOptions{Name: "my-rs"},
			logger:       zap.S(),
		}

		volumes, mounts := src.getVolumesAndMounts()

		assert.True(t, slices.ContainsFunc(mounts, func(m corev1.VolumeMount) bool {
			return m.MountPath == path.Dir(customPath) && m.SubPath == "" && m.ReadOnly
		}), "custom CAFilePath should mount at the parent directory")
		assert.False(t, slices.ContainsFunc(mounts, func(m corev1.VolumeMount) bool {
			return m.MountPath == util.TLSCaMountPath
		}), "default TLSCaMountPath should not be present in custom mode")
		assert.True(t, slices.ContainsFunc(volumes, func(v corev1.Volume) bool {
			cm := v.ConfigMap
			return cm != nil &&
				len(cm.Items) == 1 &&
				cm.Items[0].Key == tls.CAConfigMapKey &&
				cm.Items[0].Path == path.Base(customPath)
		}), "custom CAFilePath volume should map ca-pem key to the custom filename")
	})

	t.Run("default path mounts whole ConfigMap at TLSCaMountPath", func(t *testing.T) {
		src := &tlsVolumeSource{
			security: &mdbv1.Security{
				TLSConfig: &mdbv1.TLSConfig{
					Enabled: true,
					CA:      "my-ca-configmap",
				},
			},
			databaseOpts: DatabaseStatefulSetOptions{Name: "my-rs"},
			logger:       zap.S(),
		}

		volumes, mounts := src.getVolumesAndMounts()

		// Default mode: full directory mount at TLSCaMountPath, no KeyToPath items.
		assert.True(t, slices.ContainsFunc(mounts, func(m corev1.VolumeMount) bool {
			return m.MountPath == util.TLSCaMountPath
		}), "default mode should mount at TLSCaMountPath")
		assert.True(t, slices.ContainsFunc(volumes, func(v corev1.Volume) bool {
			cm := v.ConfigMap
			return cm != nil && len(cm.Items) == 0
		}), "default mode should not restrict ConfigMap keys via Items")
	})
}

func TestDatabaseStatefulSetManagedCertificateTargetTLSMounts(t *testing.T) {
	for _, tt := range []struct {
		name              string
		architecture      architectures.DefaultArchitecture
		launcherContainer string
	}{
		{name: "static", architecture: architectures.Static, launcherContainer: util.AgentContainerName},
		{name: "non-static", architecture: architectures.NonStatic, launcherContainer: util.DatabaseContainerName},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mdb := mdbv1.NewReplicaSetBuilder().
				SetSecurity(&mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{}}).
				Build()

			sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(
				GetPodEnvOptions(),
				WithDefaultArchitecture(tt.architecture),
			), zap.S())

			launcherIdx := slices.IndexFunc(sts.Spec.Template.Spec.Containers, func(c corev1.Container) bool {
				return c.Name == tt.launcherContainer
			})
			require.NotEqual(t, -1, launcherIdx, "launcher container %s must exist", tt.launcherContainer)
			mounts := sts.Spec.Template.Spec.Containers[launcherIdx].VolumeMounts

			for _, target := range []string{util.TLSCertMountPath, util.TLSCaMountPath} {
				assert.True(t, slices.ContainsFunc(mounts, func(m corev1.VolumeMount) bool {
					return m.MountPath == target
				}), "ordinary target TLS path %s must be mounted", target)
			}

			assert.False(t, slices.ContainsFunc(sts.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool {
				return strings.HasPrefix(v.Name, "appdb-handover-")
			}), "no old AppDB path volume may be constructed")
			for _, container := range sts.Spec.Template.Spec.Containers {
				assert.False(t, slices.ContainsFunc(container.VolumeMounts, func(m corev1.VolumeMount) bool {
					return strings.HasPrefix(m.Name, "appdb-handover-")
				}), "no old AppDB path mount may reach %s", container.Name)
				assert.False(t, slices.ContainsFunc(container.Env, func(e corev1.EnvVar) bool {
					return e.Name == "MDB_APPDB_MANAGED_CERTIFICATE_HANDOVER"
				}), "no handover marker may reach %s", container.Name)
			}
		})
	}
}

func Test_buildDatabaseInitContainer(t *testing.T) {
	modification := buildDatabaseInitContainer("quay.io/mongodb/mongodb-kubernetes-init-database:latest", []corev1.VolumeMount{databaseScriptsVolumeMount(false)})
	container := &corev1.Container{}
	modification(container)
	expectedVolumeMounts := []corev1.VolumeMount{{
		Name:      PvcNameDatabaseScripts,
		MountPath: PvcMountPathScripts,
		ReadOnly:  false,
	}}
	expectedContainer := &corev1.Container{
		Name:         InitDatabaseContainerName,
		Image:        "quay.io/mongodb/mongodb-kubernetes-init-database:latest",
		VolumeMounts: expectedVolumeMounts,
		SecurityContext: &corev1.SecurityContext{
			ReadOnlyRootFilesystem:   new(true),
			AllowPrivilegeEscalation: new(false),
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
			},
		},
	}
	assert.Equal(t, expectedContainer, container)
}

func createShardSpecAndDefaultCluster(client kubernetesClient.Client, sc *mdbv1.MongoDB) (*mdbv1.ShardedClusterComponentSpec, multicluster.MemberCluster) {
	shardSpec := sc.Spec.ShardSpec.DeepCopy()
	shardSpec.ClusterSpecList = mdbv1.ClusterSpecList{
		{
			ClusterName: multicluster.LegacyCentralClusterName,
			Members:     sc.Spec.MongodsPerShardCount,
		},
	}

	return shardSpec, multicluster.GetLegacyCentralMemberCluster(sc.Spec.MongodsPerShardCount, 0, client, secrets.SecretClient{KubeClient: client})
}

func createConfigSrvSpec(sc *mdbv1.MongoDB) *mdbv1.ShardedClusterComponentSpec {
	shardSpec := sc.Spec.ConfigSrvSpec.DeepCopy()
	shardSpec.ClusterSpecList = mdbv1.ClusterSpecList{
		{
			ClusterName: multicluster.LegacyCentralClusterName,
			Members:     sc.Spec.MongodsPerShardCount,
		},
	}

	return shardSpec
}

func createMongosSpec(sc *mdbv1.MongoDB) *mdbv1.ShardedClusterComponentSpec {
	shardSpec := sc.Spec.ConfigSrvSpec.DeepCopy()
	shardSpec.ClusterSpecList = mdbv1.ClusterSpecList{
		{
			ClusterName: multicluster.LegacyCentralClusterName,
			Members:     sc.Spec.MongodsPerShardCount,
		},
	}

	return shardSpec
}

// The pull policy reaches the containers through the options. The operator environment no longer
// decides it, so an empty IMAGE_PULL_POLICY does not change the rendered StatefulSet.
func TestStatefulSetUsesThePullPolicyFromTheOptions(t *testing.T) {
	for _, architecture := range []architectures.DefaultArchitecture{architectures.NonStatic, architectures.Static} {
		t.Run(string(architecture), func(t *testing.T) {
			t.Setenv(util.ImagePullPolicyEnv, "")
			rs := mdbv1.NewReplicaSetBuilder().Build()
			sts := DatabaseStatefulSet(*rs, ReplicaSetOptions(GetPodEnvOptions(),
				WithDefaultArchitecture(architecture),
				func(o *DatabaseStatefulSetOptions) { o.ImagePullPolicy = corev1.PullNever },
			), zap.S())
			// The static architecture runs the Agent in its own container, the non-static one runs it
			// in the database container. Exactly one container carries the pull policy in both.
			withPolicy := 0
			for _, c := range sts.Spec.Template.Spec.Containers {
				if c.ImagePullPolicy == corev1.PullNever {
					withPolicy++
				}
			}
			assert.Equal(t, 1, withPolicy, "the container that carries the pull policy must use the option value")
		})
	}
}

func TestStatefulSetIgnoresThePullPolicyFromTheEnvironment(t *testing.T) {
	t.Setenv(util.ImagePullPolicyEnv, string(corev1.PullAlways))
	rs := mdbv1.NewReplicaSetBuilder().Build()
	sts := DatabaseStatefulSet(*rs, ReplicaSetOptions(GetPodEnvOptions()), zap.S())
	for _, c := range sts.Spec.Template.Spec.Containers {
		assert.NotEqual(t, corev1.PullAlways, c.ImagePullPolicy, "container %s", c.Name)
	}
}

func TestStatefulsetCreationSuccessful(t *testing.T) {
	start := time.Now()
	rs := mdbv1.NewReplicaSetBuilder().Build()

	_ = DatabaseStatefulSet(*rs, ReplicaSetOptions(GetPodEnvOptions()), zap.S())
	assert.True(t, time.Since(start) < time.Second*4) // we waited only a little (considering 2 seconds of wait as well)
}

func TestDatabaseEnvVars(t *testing.T) {
	envVars := defaultPodVars()
	opts := DatabaseStatefulSetOptions{PodVars: envVars}
	podEnv := databaseEnvVars(opts)
	assert.Len(t, podEnv, 2)
	assert.Equal(t, corev1.EnvVar{Name: util.EnvVarBaseUrl, Value: "http://localhost:8080"}, podEnv[0])
	assert.Equal(t, corev1.EnvVar{Name: util.EnvVarUser, Value: "user@some.com"}, podEnv[1])

	// Project, log level, TLS, and cluster mode come from the settings file.
	envVars.SSLRequireValidMMSServerCertificates = true
	envVars.SSLMMSCAConfigMap = "custom-ca"
	podEnv = databaseEnvVars(opts)
	assert.Len(t, podEnv, 2)

	opts = DatabaseStatefulSetOptions{
		PodVars:              envVars,
		ExternalAgentVersion: "108.0.1.8800-1",
	}
	podEnv = databaseEnvVars(opts)
	var names []string
	for _, ev := range podEnv {
		names = append(names, ev.Name)
	}
	assert.Contains(t, names, util.EnvVarAgentVersion)
	for _, ev := range podEnv {
		if ev.Name == util.EnvVarAgentVersion {
			assert.Equal(t, "108.0.1.8800-1", ev.Value)
		}
	}
}

func TestDatabaseAgentSettings(t *testing.T) {
	tests := []struct {
		name           string
		variables      map[string]string
		parameters     mdbv1.StartupParameters
		externalDomain *string
		multiCluster   bool
		want           mdbv1.StartupParameters
		absent         []string
	}{
		{name: "OM defaults"},
		{
			name:      "headless",
			variables: map[string]string{util.EnvVarBaseUrl: "", util.EnvVarProjectId: ""},
			want:      mdbv1.StartupParameters{"mmsGroupId": "", "cluster": "/var/lib/mongodb-automation/cluster-config.json", "serveStatusPort": "5000"},
			absent:    []string{"mmsBaseUrl", "mmsApiKeyExec"},
		},
		{
			// An explicit empty value cannot mean "connect to an empty URL". It must not wipe the
			// environment-derived mode, which would leave neither mmsBaseUrl nor the headless keys.
			name:       "explicit empty mmsBaseUrl is treated as unset",
			variables:  map[string]string{util.EnvVarBaseUrl: "https://ops-manager.example.com"},
			parameters: mdbv1.StartupParameters{"mmsBaseUrl": ""},
			want:       mdbv1.StartupParameters{"mmsBaseUrl": "https://ops-manager.example.com"},
			absent:     []string{"cluster", "serveStatusPort"},
		},
		{
			name:      "static binaries and download base",
			variables: map[string]string{"MDB_STATIC_CONTAINERS_ARCHITECTURE": "true", DownloadBaseEnv: "/custom/download"},
			want:      mdbv1.StartupParameters{"operatorMode": "true", "binariesFixedPath": "/custom/download/mongod/bin"},
			absent:    []string{"useLocalMongoDbTools"},
		},
		{
			name:       "static-ga uses agent image tools",
			variables:  map[string]string{StaticContainersArchitectureEnv: "static-ga"},
			parameters: mdbv1.StartupParameters{"mongodbToolsPath": "/other/tools"},
			want:       mdbv1.StartupParameters{"operatorMode": "true", "mongodbToolsPath": "/tools", "mongodProxyAddress": MongodbProxyAddress},
			absent:     []string{"binariesFixedPath", "useLocalMongoDbTools"},
		},
		{
			name:       "customer settings win including unknown keys",
			parameters: mdbv1.StartupParameters{"logLevel": "DEBUG", "logFile": "/custom logs/agent.log", "maxLogFileDurationHrs": "12", "futureAgentSetting": "one,two=three"},
			want:       mdbv1.StartupParameters{"logLevel": "DEBUG", "logFile": "/custom logs/agent.log", "maxLogFileDurationHrs": "12", "futureAgentSetting": "one,two=three"},
		},
		{
			name:       "leading dash on a startupOptions key is accepted",
			parameters: mdbv1.StartupParameters{"-logLevel": "DEBUG", "-futureAgentSetting": "one"},
			want:       mdbv1.StartupParameters{"logLevel": "DEBUG", "futureAgentSetting": "one"},
			absent:     []string{"-logLevel", "-futureAgentSetting"},
		},
		{
			name:       "a key without the dash wins over the same key with one",
			parameters: mdbv1.StartupParameters{"-logLevel": "DEBUG", "logLevel": "WARN"},
			want:       mdbv1.StartupParameters{"logLevel": "WARN"},
		},
		{
			name:       "leading dash on special keys behaves like the plain key",
			parameters: mdbv1.StartupParameters{"-mmsApiKey": "secret-api-key-value", "-mmsBaseUrl": ""},
			absent:     []string{"mmsApiKey", "-mmsApiKey", "-mmsBaseUrl"},
		},
		{
			name:       "intentional empty setting is preserved",
			parameters: mdbv1.StartupParameters{"futureAgentSetting": ""},
			want:       mdbv1.StartupParameters{"futureAgentSetting": ""},
		},
		{
			name:       "raw credentials and identity stay outside the shared file",
			parameters: mdbv1.StartupParameters{"mmsApiKey": "secret-api-key-value", "overrideLocalHost": "customer.example.com"},
			absent:     []string{"mmsApiKey", "overrideLocalHost"},
		},
		{
			name:       "empty API key falls back to the project key",
			parameters: mdbv1.StartupParameters{"mmsApiKey": ""},
			want:       mdbv1.StartupParameters{"mmsApiKeyExec": "cat '/mongodb-automation/agent-api-key/agentApiKey'"},
		},
		{
			name:       "customer credential command wins",
			parameters: mdbv1.StartupParameters{"mmsApiKey": "secret-api-key-value", "mmsApiKeyExec": "cat /custom/key"},
			want:       mdbv1.StartupParameters{"mmsApiKeyExec": "cat /custom/key"},
			absent:     []string{"mmsApiKey"},
		},
		{
			name:       "empty credential command falls back to generated command",
			parameters: mdbv1.StartupParameters{"mmsApiKeyExec": ""},
			want:       mdbv1.StartupParameters{"mmsApiKeyExec": "cat '/mongodb-automation/agent-api-key/agentApiKey'"},
		},
		{
			name:      "effective TLS and runtime directories",
			variables: map[string]string{"MMS_HOME": "/custom/automation", "MMS_LOG_DIR": "/custom/logs", util.EnvVarSSLRequireValidMMSCertificates: "false", util.EnvVarSSLTrustedMMSServerCertificate: "/custom/ca.pem"},
			want:      mdbv1.StartupParameters{"pidfilepath": "/custom/automation/mongodb-mms-automation-agent.pid", "healthCheckFilePath": "/custom/logs/agent-health-status.json", "tlsRequireValidMMSServerCertificates": "false", "httpsCAFile": path.Join(caCertMountPath, util.CaCertMMS), "mmsApiKeyExec": "cat '/mongodb-automation/agent-api-key/agentApiKey'"},
		},
		{
			name:      "credential paths are shell quoted",
			variables: map[string]string{"MMS_HOME": "/custom O'Reilly/$HOME"},
			want:      mdbv1.StartupParameters{"pidfilepath": "/custom O'Reilly/$HOME/mongodb-mms-automation-agent.pid", "mmsApiKeyExec": "cat '/mongodb-automation/agent-api-key/agentApiKey'"},
		},
		{name: "external domain", externalDomain: new("example.com"), want: mdbv1.StartupParameters{"ephemeralPortOffset": "1"}},
		{name: "multi cluster", multiCluster: true, want: mdbv1.StartupParameters{"ephemeralPortOffset": "1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			variables := map[string]string{util.EnvVarBaseUrl: "https://ops-manager.example.com/", util.EnvVarProjectId: "project"}
			maps.Copy(variables, tt.variables)
			podVars := &env.PodEnvVars{
				BaseURL:   variables[util.EnvVarBaseUrl],
				ProjectID: variables[util.EnvVarProjectId],
				LogLevel:  variables[util.EnvVarLogLevel],
			}
			podVars.SSLRequireValidMMSServerCertificates = true
			if variables[util.EnvVarSSLRequireValidMMSCertificates] == "false" {
				podVars.SSLRequireValidMMSServerCertificates = false
			}
			if variables[util.EnvVarSSLTrustedMMSServerCertificate] != "" {
				podVars.SSLMMSCAConfigMap = "custom-ca"
			}
			opts := DatabaseStatefulSetOptions{
				AgentConfig:      &mdbv1.AgentConfig{StartupParameters: tt.parameters},
				MultiClusterMode: tt.multiCluster,
				PodVars:          podVars,
			}
			if tt.externalDomain != nil {
				opts.ExternalAccessConfiguration = &mdbv1.ExternalAccessConfiguration{ExternalDomain: tt.externalDomain}
			}
			original := maps.Clone(tt.parameters)
			settings := databaseAgentSettings(opts, newAgentRuntime(variables))
			assert.Equal(t, original, tt.parameters)
			expected := mdbv1.StartupParameters{
				"mmsBaseUrl":                           "https://ops-manager.example.com",
				"mmsGroupId":                           "project",
				"pidfilepath":                          "/mongodb-automation/mongodb-mms-automation-agent.pid",
				"maxLogFileDurationHrs":                "24",
				"logLevel":                             "INFO",
				"logFile":                              "/var/log/mongodb-mms-automation/automation-agent.log",
				"healthCheckFilePath":                  "/var/log/mongodb-mms-automation/agent-health-status.json",
				"tlsRequireValidMMSServerCertificates": "true",
				"useLocalMongoDbTools":                 "true",
				"mmsApiKeyExec":                        "cat '/mongodb-automation/agent-api-key/agentApiKey'",
			}
			maps.Copy(expected, tt.want)
			for _, key := range tt.absent {
				delete(expected, key)
			}
			assert.Equal(t, expected, settings)
			content, err := settings.ToSettingsFile()
			require.NoError(t, err)
			assert.NotContains(t, content, "secret-api-key-value")
		})
	}
}

func TestAutomationLogEnvironmentAcceptsLeadingDash(t *testing.T) {
	envVars := getAutomationLogEnvVars(mdbv1.StartupParameters{"-logFile": "/custom/agent.log"})
	assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentEnv, Value: "/custom/agent.log"})
}

func TestResolveAgentSettingsReturnsNewSettings(t *testing.T) {
	base := mdbv1.StartupParameters{"logLevel": "INFO", "mmsBaseUrl": "https://ops-manager.example.com"}
	original := maps.Clone(base)

	resolved := resolveAgentSettings(base, AgentSettingsSource{Config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"logLevel": "DEBUG"}}})

	assert.Equal(t, original, base, "the base settings must not be modified")
	assert.Equal(t, "DEBUG", resolved["logLevel"])
	assert.Equal(t, "cat '/mongodb-automation/agent-api-key/agentApiKey'", resolved["mmsApiKeyExec"])
}

func TestDatabaseAgentSettingsConfigMap(t *testing.T) {
	for _, architecture := range []architectures.DefaultArchitecture{architectures.Static, architectures.NonStatic} {
		t.Run(string(architecture), func(t *testing.T) {
			mdb := mdbv1.NewReplicaSetBuilder().SetName("my-rs").SetNamespace("my-ns").SetAgentConfig(mdbv1.AgentConfig{
				StartupParameters: mdbv1.StartupParameters{"logLevel": "DEBUG", "mmsApiKey": "secret-api-key-value", "overrideLocalHost": "customer.example.com"},
			}).Build()
			options := ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architecture))
			sts := DatabaseStatefulSet(*mdb, options, zap.S())
			cm, err := DatabaseAgentSettingsConfigMap(sts, *AgentContainer(sts), options(*mdb))
			require.NoError(t, err)
			assert.Equal(t, "my-rs-agent-settings", cm.Name)
			assert.Equal(t, sts.Namespace, cm.Namespace)
			assert.Equal(t, sts.Labels, cm.Labels)
			assert.Equal(t, sts.OwnerReferences, cm.OwnerReferences)
			require.Len(t, cm.Data, 1)
			content := cm.Data[util.AgentSettingsFileName]
			assert.Contains(t, content, "logLevel=DEBUG\n")
			assert.Contains(t, content, "mmsApiKeyExec=cat '/mongodb-automation/agent-api-key/agentApiKey'\n")
			assert.NotContains(t, content, "secret-api-key-value")
			assert.NotContains(t, content, "overrideLocalHost=")
			if architecture == architectures.Static {
				assert.Contains(t, content, "operatorMode=true\n")
			} else {
				assert.Contains(t, content, "useLocalMongoDbTools=true\n")
			}
		})
	}
	t.Run("invalid merged settings return no ConfigMap", func(t *testing.T) {
		mdb := mdbv1.NewReplicaSetBuilder().SetAgentConfig(mdbv1.AgentConfig{
			StartupParameters: mdbv1.StartupParameters{"logLevel": "INFO\nmmsApiKey=secret-api-key-value"},
		}).Build()
		options := ReplicaSetOptions(GetPodEnvOptions())
		sts := DatabaseStatefulSet(*mdb, options, zap.S())
		cm, err := DatabaseAgentSettingsConfigMap(sts, *AgentContainer(sts), options(*mdb))
		require.Error(t, err)
		assert.Empty(t, cm.Data)
		assert.NotContains(t, err.Error(), "secret-api-key-value")
	})
	t.Run("settings path does not generate AGENT_FLAGS", func(t *testing.T) {
		mdb := mdbv1.NewReplicaSetBuilder().Build()
		options := ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic))
		sts := DatabaseStatefulSet(*mdb, options, zap.S())
		cm, err := DatabaseAgentSettingsConfigMap(sts, *AgentContainer(sts), options(*mdb))
		require.NoError(t, err)
		assert.NotEmpty(t, cm.Data)
		variables := env.ToMap(sts.Spec.Template.Spec.Containers[0].Env...)
		assert.NotContains(t, variables, "AGENT_FLAGS")
	})
}

func TestDatabaseAgentBootstrapCA(t *testing.T) {
	for _, architecture := range []architectures.DefaultArchitecture{architectures.Static, architectures.NonStatic} {
		t.Run(string(architecture), func(t *testing.T) {
			mdb := mdbv1.NewReplicaSetBuilder().Build()
			options := ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architecture), func(opts *DatabaseStatefulSetOptions) {
				opts.PodVars.SSLMMSCAConfigMap = "custom-ca"
			})
			sts := DatabaseStatefulSet(*mdb, options, zap.S())
			agent := AgentContainer(sts)
			require.NotNil(t, agent)
			caPath := path.Join(caCertMountPath, util.CaCertMMS)
			assert.Equal(t, caPath, env.ToMap(agent.Env...)[util.EnvVarSSLTrustedMMSServerCertificate])
			assert.Contains(t, agent.VolumeMounts, corev1.VolumeMount{Name: CaCertName, MountPath: caCertMountPath, ReadOnly: true})
			assert.True(t, slices.ContainsFunc(sts.Spec.Template.Spec.Volumes, func(volume corev1.Volume) bool {
				return volume.Name == CaCertName && volume.ConfigMap != nil && volume.ConfigMap.Name == "custom-ca"
			}))
			cm, err := DatabaseAgentSettingsConfigMap(sts, *AgentContainer(sts), options(*mdb))
			require.NoError(t, err)
			assert.Contains(t, cm.Data[util.AgentSettingsFileName], "httpsCAFile="+caPath+"\n")
		})
	}
}

func TestDatabaseAgentSettingsPreservesLiteralVariables(t *testing.T) {
	for _, architecture := range []architectures.DefaultArchitecture{architectures.Static, architectures.NonStatic} {
		for _, tc := range []struct {
			name  string
			value string
			env   []corev1.EnvVar
		}{
			{name: "unknown variable", value: "pa$word"},
			{name: "literal environment", value: "$LOG_ROOT/agent.log", env: []corev1.EnvVar{{Name: "LOG_ROOT", Value: "/var/log/custom"}}},
			{name: "braced literal environment", value: "${LOG_ROOT}/agent.log", env: []corev1.EnvVar{{Name: "LOG_ROOT", Value: "/var/log/custom"}}},
			{name: "runtime environment", value: "$LOG_ROOT/agent.log", env: []corev1.EnvVar{{Name: "LOG_ROOT", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "runtime"}, Key: "root"}}}}},
		} {
			t.Run(string(architecture)+"/"+tc.name, func(t *testing.T) {
				mdb := mdbv1.NewReplicaSetBuilder().SetAgentConfig(mdbv1.AgentConfig{
					StartupParameters: mdbv1.StartupParameters{"logFile": tc.value},
				}).Build()
				options := ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architecture))
				sts := DatabaseStatefulSet(*mdb, options, zap.S())
				agent := AgentContainer(sts)
				require.NotNil(t, agent)
				container.WithEnvs(tc.env...)(agent)
				cm, err := DatabaseAgentSettingsConfigMap(sts, *AgentContainer(sts), options(*mdb))
				require.NoError(t, err)
				assert.Contains(t, cm.Data[util.AgentSettingsFileName], "logFile="+tc.value+"\n")
			})
		}
	}
}

func TestDatabaseAgentRejectsRuntimeSettingsEnvironment(t *testing.T) {
	for _, architecture := range []architectures.DefaultArchitecture{architectures.Static, architectures.NonStatic} {
		for _, variableName := range []string{
			util.EnvVarBaseUrl,
			util.EnvVarProjectId,
			util.EnvVarLogLevel,
			"MMS_HOME",
			"MMS_LOG_DIR",
			"MDB_STATIC_CONTAINERS_ARCHITECTURE",
			DownloadBaseEnv,
			util.EnvVarMultiClusterMode,
			util.EnvVarSSLRequireValidMMSCertificates,
			util.EnvVarSSLTrustedMMSServerCertificate,
		} {
			for _, expression := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/expression=%t", architecture, variableName, expression), func(t *testing.T) {
					mdb := mdbv1.NewReplicaSetBuilder().Build()
					options := ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architecture), func(opts *DatabaseStatefulSetOptions) {
						opts.PodVars.BaseURL = "https://ops-manager.example.com"
					})
					sts := DatabaseStatefulSet(*mdb, options, zap.S())
					agent := container.GetByName(util.AgentContainerName, sts.Spec.Template.Spec.Containers)
					if agent == nil {
						agent = container.GetByName(util.DatabaseContainerName, sts.Spec.Template.Spec.Containers)
					}
					variable := corev1.EnvVar{Name: variableName, Value: "$(RUNTIME_VALUE)"}
					if !expression {
						variable.Value = ""
						variable.ValueFrom = &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "runtime"}, Key: "value"}}
					}
					container.WithEnvs(variable)(agent)
					_, err := DatabaseAgentSettingsConfigMap(sts, *AgentContainer(sts), options(*mdb))
					require.Error(t, err)
					assert.Contains(t, err.Error(), variableName)
					assert.Contains(t, err.Error(), "agent.startupOptions")
				})
			}
		}
	}
}

func TestDatabaseAgentSettingsUseOperatorPodVars(t *testing.T) {
	mdb := mdbv1.NewReplicaSetBuilder().Build()
	options := ReplicaSetOptions(GetPodEnvOptions(),
		WithDefaultArchitecture(architectures.NonStatic),
		func(opts *DatabaseStatefulSetOptions) {
			opts.PodVars.BaseURL = "https://operator.example.com"
		})
	sts := DatabaseStatefulSet(*mdb, options, zap.S())
	agent := container.GetByName(util.AgentContainerName, sts.Spec.Template.Spec.Containers)
	if agent == nil {
		agent = container.GetByName(util.DatabaseContainerName, sts.Spec.Template.Spec.Containers)
	}
	container.WithEnvs(corev1.EnvVar{Name: util.EnvVarBaseUrl, Value: "https://pod-template.example.com"})(agent)

	cm, err := DatabaseAgentSettingsConfigMap(sts, *AgentContainer(sts), options(*mdb))
	require.NoError(t, err)
	settings := cm.Data[util.AgentSettingsFileName]
	assert.Contains(t, settings, "mmsBaseUrl=https://operator.example.com\n")
	assert.NotContains(t, settings, "pod-template.example.com")
}

func TestDatabaseAgentCredentialCommandUsesFixedKeyPath(t *testing.T) {
	mdb := mdbv1.NewReplicaSetBuilder().Build()
	options := ReplicaSetOptions(GetPodEnvOptions(),
		func(opts *DatabaseStatefulSetOptions) { opts.PodVars.BaseURL = "https://ops-manager.example.com" },
		WithDefaultArchitecture(architectures.NonStatic))
	sts := DatabaseStatefulSet(*mdb, options, zap.S())
	agent := container.GetByName(util.DatabaseContainerName, sts.Spec.Template.Spec.Containers)
	container.WithEnvs(corev1.EnvVar{Name: "MMS_HOME", Value: "/custom/home"})(agent)
	cm, err := DatabaseAgentSettingsConfigMap(sts, *AgentContainer(sts), options(*mdb))
	require.NoError(t, err)
	var command string
	for line := range strings.SplitSeq(cm.Data[util.AgentSettingsFileName], "\n") {
		if value, ok := strings.CutPrefix(line, "mmsApiKeyExec="); ok {
			command = value
		}
	}
	require.NotEmpty(t, command)
	// Both the generated key Secret and the override Secret mount at a fixed path.
	// MMS_HOME controls the pidfile only.
	assert.Contains(t, command, "cat '/mongodb-automation/agent-api-key/agentApiKey'")
	assert.NotContains(t, command, "MMS_HOME")
	assert.NotContains(t, command, `if [ -n "${BASE_URL%/}" ]; then`)
}

func TestLabelsAndAnotations(t *testing.T) {
	labels := map[string]string{"l1": "val1", "l2": "val2"}
	annotations := map[string]string{"a1": "val1", "a2": "val2"}

	mdb := mdbv1.NewReplicaSetBuilder().SetAnnotations(annotations).SetLabels(labels).Build()
	sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions()), zap.S())

	labels["app"] = "test-mdb-svc"
	assert.Equal(t, labels, sts.Labels)
}

func TestLogConfigurationToEnvVars(t *testing.T) {
	var parameters mdbv1.StartupParameters = map[string]string{
		"a":       "1",
		"logFile": "/var/log/mongodb-mms-automation/log.file",
	}
	additionalMongodConfig := mdbv1.NewEmptyAdditionalMongodConfig()
	additionalMongodConfig.AddOption("auditLog", map[string]any{
		"destination": "file",
		"format":      "JSON",
		"path":        "/var/log/mongodb-mms-automation/audit.log",
	})

	envVars := logConfigurationToEnvVars(parameters, additionalMongodConfig)
	assert.Len(t, envVars, 6)

	logFileAutomationAgentEnvVar := corev1.EnvVar{Name: LogFileAutomationAgentEnv, Value: path.Join(util.PvcMountPathLogs, "log.file")}
	logFileAutomationAgentVerboseEnvVar := corev1.EnvVar{Name: LogFileAutomationAgentVerboseEnv, Value: path.Join(util.PvcMountPathLogs, "log-verbose.file")}
	logFileAutomationAgentDefaultEnvVar := corev1.EnvVar{Name: LogFileAutomationAgentEnv, Value: path.Join(util.PvcMountPathLogs, "automation-agent.log")}
	logFileAutomationAgentVerboseDefaultEnvVar := corev1.EnvVar{Name: LogFileAutomationAgentVerboseEnv, Value: path.Join(util.PvcMountPathLogs, "automation-agent-verbose.log")}
	logFileMongoDBAuditEnvVar := corev1.EnvVar{Name: LogFileMongoDBAuditEnv, Value: path.Join(util.PvcMountPathLogs, "audit.log")}
	logFileMongoDBAuditDefaultEnvVar := corev1.EnvVar{Name: LogFileMongoDBAuditEnv, Value: path.Join(util.PvcMountPathLogs, "mongodb-audit.log")}
	logFileMongoDBEnvVar := corev1.EnvVar{Name: LogFileMongoDBEnv, Value: path.Join(util.PvcMountPathLogs, "mongodb.log")}
	logFileAgentMonitoringEnvVar := corev1.EnvVar{Name: LogFileAgentMonitoringEnv, Value: path.Join(util.PvcMountPathLogs, "monitoring-agent.log")}
	logFileAgentBackupEnvVar := corev1.EnvVar{Name: LogFileAgentBackupEnv, Value: path.Join(util.PvcMountPathLogs, "backup-agent.log")}

	numberOfLogFilesInEnvVars := 6

	t.Run("automation log is changed and audit log is changed", func(t *testing.T) {
		envVars := logConfigurationToEnvVars(parameters, additionalMongodConfig)
		assert.Len(t, envVars, numberOfLogFilesInEnvVars)
		assert.Contains(t, envVars, logFileAutomationAgentEnvVar)
		assert.Contains(t, envVars, logFileAutomationAgentVerboseEnvVar)
		assert.Contains(t, envVars, logFileMongoDBAuditEnvVar)
		assert.Contains(t, envVars, logFileMongoDBEnvVar)
		assert.Contains(t, envVars, logFileAgentMonitoringEnvVar)
		assert.Contains(t, envVars, logFileAgentBackupEnvVar)
	})

	t.Run("automation log is changed and audit log is default", func(t *testing.T) {
		envVars := logConfigurationToEnvVars(parameters, additionalMongodConfig)
		assert.Len(t, envVars, numberOfLogFilesInEnvVars)
		assert.Contains(t, envVars, logFileAutomationAgentEnvVar)
		assert.Contains(t, envVars, logFileAutomationAgentVerboseEnvVar)
		assert.Contains(t, envVars, logFileMongoDBAuditEnvVar)
		assert.Contains(t, envVars, logFileMongoDBEnvVar)
		assert.Contains(t, envVars, logFileAgentMonitoringEnvVar)
		assert.Contains(t, envVars, logFileAgentBackupEnvVar)
	})

	t.Run("automation log is default and audit log is changed", func(t *testing.T) {
		envVars = logConfigurationToEnvVars(map[string]string{}, additionalMongodConfig)
		assert.Len(t, envVars, numberOfLogFilesInEnvVars)
		assert.Contains(t, envVars, logFileAutomationAgentDefaultEnvVar)
		assert.Contains(t, envVars, logFileAutomationAgentVerboseDefaultEnvVar)
		assert.Contains(t, envVars, logFileMongoDBAuditEnvVar)
		assert.Contains(t, envVars, logFileMongoDBEnvVar)
		assert.Contains(t, envVars, logFileAgentMonitoringEnvVar)
		assert.Contains(t, envVars, logFileAgentBackupEnvVar)
	})

	t.Run("all log files are default", func(t *testing.T) {
		envVars = logConfigurationToEnvVars(map[string]string{"other": "value"}, mdbv1.NewEmptyAdditionalMongodConfig().AddOption("other", "value"))
		assert.Len(t, envVars, numberOfLogFilesInEnvVars)
		assert.Contains(t, envVars, logFileAutomationAgentDefaultEnvVar)
		assert.Contains(t, envVars, logFileAutomationAgentVerboseDefaultEnvVar)
		assert.Contains(t, envVars, logFileMongoDBAuditDefaultEnvVar)
		assert.Contains(t, envVars, logFileMongoDBEnvVar)
		assert.Contains(t, envVars, logFileAgentMonitoringEnvVar)
		assert.Contains(t, envVars, logFileAgentBackupEnvVar)
	})
}

func TestGetAutomationLogEnvVars(t *testing.T) {
	t.Run("automation log file with extension", func(t *testing.T) {
		envVars := getAutomationLogEnvVars(map[string]string{"logFile": "path/to/log.file"})
		assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentEnv, Value: "path/to/log.file"})
		assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentVerboseEnv, Value: "path/to/log-verbose.file"})
	})

	t.Run("automation log file without extension", func(t *testing.T) {
		envVars := getAutomationLogEnvVars(map[string]string{"logFile": "path/to/logfile"})
		assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentEnv, Value: "path/to/logfile"})
		assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentVerboseEnv, Value: "path/to/logfile-verbose"})
	})
	t.Run("invalid automation log file is not crashing", func(t *testing.T) {
		envVars := getAutomationLogEnvVars(map[string]string{"logFile": "path/to/"})
		assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentEnv, Value: "path/to/"})
		assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentVerboseEnv, Value: "path/to/-verbose"})
	})

	t.Run("empty automation log file is falling back to default names", func(t *testing.T) {
		envVars := getAutomationLogEnvVars(map[string]string{"logFile": ""})
		assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentEnv, Value: path.Join(util.PvcMountPathLogs, "automation-agent.log")})
		assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentVerboseEnv, Value: path.Join(util.PvcMountPathLogs, "automation-agent-verbose.log")})
	})

	t.Run("not set logFile cause falling back to default names", func(t *testing.T) {
		envVars := getAutomationLogEnvVars(map[string]string{})
		assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentEnv, Value: path.Join(util.PvcMountPathLogs, "automation-agent.log")})
		assert.Contains(t, envVars, corev1.EnvVar{Name: LogFileAutomationAgentVerboseEnv, Value: path.Join(util.PvcMountPathLogs, "automation-agent-verbose.log")})
	})
}

func TestDatabaseStatefulSet_DownloadBaseEnvVar(t *testing.T) {
	t.Run("static architecture sets MMS_DOWNLOAD_BASE to the configured value", func(t *testing.T) {
		mdb := mdbv1.NewReplicaSetBuilder().Build()
		mdb.Spec.DownloadBase = "/custom/download/base"

		sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.Static)), zap.S())

		agentIdx := slices.IndexFunc(sts.Spec.Template.Spec.Containers, func(c corev1.Container) bool {
			return c.Name == util.AgentContainerName
		})
		require.NotEqual(t, -1, agentIdx)
		assert.Contains(t, sts.Spec.Template.Spec.Containers[agentIdx].Env,
			corev1.EnvVar{Name: DownloadBaseEnv, Value: "/custom/download/base"})
	})

	t.Run("non-static architecture sets MMS_DOWNLOAD_BASE to the configured value", func(t *testing.T) {
		t.Setenv(architectures.DefaultEnvArchitecture, string(architectures.NonStatic))

		mdb := mdbv1.NewReplicaSetBuilder().Build()
		mdb.Spec.DownloadBase = "/custom/download/base"

		sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions()), zap.S())

		agentIdx := slices.IndexFunc(sts.Spec.Template.Spec.Containers, func(c corev1.Container) bool {
			return c.Name == util.DatabaseContainerName
		})
		require.NotEqual(t, -1, agentIdx)
		assert.Contains(t, sts.Spec.Template.Spec.Containers[agentIdx].Env,
			corev1.EnvVar{Name: DownloadBaseEnv, Value: "/custom/download/base"})
	})

	t.Run("default download base does not set MMS_DOWNLOAD_BASE", func(t *testing.T) {
		t.Setenv(architectures.DefaultEnvArchitecture, string(architectures.NonStatic))

		// No DownloadBase configured, so GetDownloadBase returns util.DefaultPvcMmsMountPath.
		mdb := mdbv1.NewReplicaSetBuilder().Build()

		sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions()), zap.S())

		agentIdx := slices.IndexFunc(sts.Spec.Template.Spec.Containers, func(c corev1.Container) bool {
			return c.Name == util.DatabaseContainerName
		})
		require.NotEqual(t, -1, agentIdx)
		for _, env := range sts.Spec.Template.Spec.Containers[agentIdx].Env {
			assert.NotEqual(t, DownloadBaseEnv, env.Name)
		}
	})
}

func TestBuildStatefulSet_ShardedCustomDownloadBase(t *testing.T) {
	t.Setenv(architectures.DefaultEnvArchitecture, string(architectures.NonStatic))

	sc := mdbv1.NewClusterBuilder().Build()
	sc.Spec.DownloadBase = "/custom/download/base"

	kubeClient, _ := mock.NewDefaultFakeClient(sc)
	shardSpec, memberCluster := createShardSpecAndDefaultCluster(kubeClient, sc)
	configServerSpec := createConfigSrvSpec(sc)
	mongosSpec := createMongosSpec(sc)

	withPodVars := func(options *DatabaseStatefulSetOptions) {
		options.PodVars = defaultPodVars()
	}

	cases := map[string]func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions{
		"shard":        ShardOptions(0, shardSpec, memberCluster.Name, withPodVars),
		"configserver": ConfigServerOptions(configServerSpec, memberCluster.Name, withPodVars),
		"mongos":       MongosOptions(mongosSpec, memberCluster.Name, withPodVars),
	}

	for name, optFunc := range cases {
		t.Run(name, func(t *testing.T) {
			set := DatabaseStatefulSet(*sc, optFunc, zap.S())
			assertAgentDownloadMount(t, set, "/custom/download/base")
		})
	}
}

func TestDatabaseStatefulSet_StaticContainersEnvVars(t *testing.T) {
	tests := []struct {
		name                 string
		defaultArchitecture  string
		annotations          map[string]string
		expectedEnvVar       corev1.EnvVar
		expectAgentContainer bool
	}{
		{
			name:                 "Default architecture - static, no annotations",
			defaultArchitecture:  string(architectures.Static),
			annotations:          nil,
			expectedEnvVar:       corev1.EnvVar{Name: "MDB_STATIC_CONTAINERS_ARCHITECTURE", Value: "true"},
			expectAgentContainer: true,
		},
		{
			name:                 "Default architecture - non-static, annotations - static",
			defaultArchitecture:  string(architectures.NonStatic),
			annotations:          map[string]string{architectures.ArchitectureAnnotation: string(architectures.Static)},
			expectedEnvVar:       corev1.EnvVar{Name: "MDB_STATIC_CONTAINERS_ARCHITECTURE", Value: "true"},
			expectAgentContainer: true,
		},
		{
			name:                 "Default architecture - non-static, no annotations",
			defaultArchitecture:  string(architectures.NonStatic),
			annotations:          nil,
			expectedEnvVar:       corev1.EnvVar{},
			expectAgentContainer: false,
		},
		{
			name:                 "Default architecture - static, annotations - non-static",
			defaultArchitecture:  string(architectures.Static),
			annotations:          map[string]string{architectures.ArchitectureAnnotation: string(architectures.NonStatic)},
			expectedEnvVar:       corev1.EnvVar{},
			expectAgentContainer: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mdb := mdbv1.NewReplicaSetBuilder().SetAnnotations(tt.annotations).Build()
			sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.DefaultArchitecture(tt.defaultArchitecture))), zap.S())

			agentContainerIdx := slices.IndexFunc(sts.Spec.Template.Spec.Containers, func(container corev1.Container) bool {
				return container.Name == util.AgentContainerName
			})
			if tt.expectAgentContainer {
				require.NotEqual(t, -1, agentContainerIdx)
				assert.Contains(t, sts.Spec.Template.Spec.Containers[agentContainerIdx].Env, tt.expectedEnvVar)
			} else {
				// In non-static architecture there is no agent container
				// so the index should be -1.
				require.Equal(t, -1, agentContainerIdx)
			}
		})
	}
}

func TestDatabaseStatefulSet_StaticGAInfraRevisionEnvVar(t *testing.T) {
	expectedInfraRevisionEnvVar := corev1.EnvVar{
		Name: util.InfraRevisionEnv,
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels['controller-revision-hash']"},
		},
	}

	tests := []struct {
		name                           string
		defaultArchitecture            architectures.DefaultArchitecture
		annotations                    map[string]string
		expectedAgentInfraRevisionEnvs []corev1.EnvVar
	}{
		{
			name:                           "annotation static-ga",
			defaultArchitecture:            architectures.NonStatic,
			annotations:                    map[string]string{architectures.ArchitectureAnnotation: string(architectures.StaticGA)},
			expectedAgentInfraRevisionEnvs: []corev1.EnvVar{expectedInfraRevisionEnvVar},
		},
		{
			name:                           "operator default static-ga",
			defaultArchitecture:            architectures.StaticGA,
			expectedAgentInfraRevisionEnvs: []corev1.EnvVar{expectedInfraRevisionEnvVar},
		},
		{
			name:                "annotation static",
			defaultArchitecture: architectures.NonStatic,
			annotations:         map[string]string{architectures.ArchitectureAnnotation: string(architectures.Static)},
		},
		{
			name:                "annotation non-static",
			defaultArchitecture: architectures.Static,
			annotations:         map[string]string{architectures.ArchitectureAnnotation: string(architectures.NonStatic)},
		},
		{
			name:                "operator default non-static",
			defaultArchitecture: architectures.NonStatic,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mdb := mdbv1.NewReplicaSetBuilder().SetAnnotations(tt.annotations).Build()
			sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(tt.defaultArchitecture)), zap.S())

			agentIdx := slices.IndexFunc(sts.Spec.Template.Spec.Containers, func(container corev1.Container) bool {
				return container.Name == util.AgentContainerName
			})
			if len(tt.expectedAgentInfraRevisionEnvs) > 0 {
				require.NotEqual(t, -1, agentIdx)
			}

			for i, container := range sts.Spec.Template.Spec.Containers {
				infraRevisionEnvs := envVarsNamed(container.Env, util.InfraRevisionEnv)
				if i == agentIdx {
					assert.ElementsMatch(t, tt.expectedAgentInfraRevisionEnvs, infraRevisionEnvs)
					continue
				}
				assert.Empty(t, infraRevisionEnvs, "container %q must not get %s", container.Name, util.InfraRevisionEnv)
			}
		})
	}
}

func TestDatabaseStatefulSet_UpdateStrategy(t *testing.T) {
	staticGAAnnotations := map[string]string{architectures.ArchitectureAnnotation: string(architectures.StaticGA)}

	newReplicaSet := func() mdbv1.MongoDB {
		return *mdbv1.NewReplicaSetBuilder().SetAnnotations(staticGAAnnotations).Build()
	}

	sharded := mdbv1.NewDefaultShardedClusterBuilder().SetAnnotations(staticGAAnnotations).Build()
	// single-cluster StatefulSet construction looks up the member cluster in each tier's ClusterSpecList,
	// which the reconciler normally populates during defaulting.
	for _, componentSpec := range []*mdbv1.ShardedClusterComponentSpec{sharded.Spec.ConfigSrvSpec, sharded.Spec.MongosSpec, sharded.Spec.ShardSpec} {
		componentSpec.ClusterSpecList = mdbv1.ClusterSpecList{
			{ClusterName: multicluster.LegacyCentralClusterName, Members: 3},
		}
	}

	// An empty expectedStrategy means the strategy is left unset, so the API server default (RollingUpdate) applies as before.
	tests := []struct {
		name             string
		mdb              mdbv1.MongoDB
		stsOptFunc       func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions
		expectedStrategy appsv1.StatefulSetUpdateStrategyType
	}{
		{
			name:             "static-ga via annotation replica set",
			mdb:              newReplicaSet(),
			stsOptFunc:       ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
			expectedStrategy: appsv1.OnDeleteStatefulSetStrategyType,
		},
		{
			name:             "static-ga via operator default replica set",
			mdb:              *mdbv1.NewReplicaSetBuilder().Build(),
			stsOptFunc:       ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.StaticGA)),
			expectedStrategy: appsv1.OnDeleteStatefulSetStrategyType,
		},
		{
			name:       "static replica set",
			mdb:        *mdbv1.NewReplicaSetBuilder().SetAnnotations(map[string]string{architectures.ArchitectureAnnotation: string(architectures.Static)}).Build(),
			stsOptFunc: ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
		},
		{
			name:       "non-static replica set",
			mdb:        *mdbv1.NewReplicaSetBuilder().Build(),
			stsOptFunc: ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
		},
		{
			name:       "static-ga standalone",
			mdb:        *mdbv1.NewStandaloneBuilder().SetAnnotations(staticGAAnnotations).Build(),
			stsOptFunc: StandaloneOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
		},
		{
			name:       "static-ga config server",
			mdb:        *sharded,
			stsOptFunc: ConfigServerOptions(sharded.Spec.ConfigSrvSpec, multicluster.LegacyCentralClusterName, GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
		},
		{
			name: "static-ga replica set with user RollingUpdate override",
			mdb:  newReplicaSet(),
			stsOptFunc: ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic), func(options *DatabaseStatefulSetOptions) {
				options.StatefulSetSpecOverride = &appsv1.StatefulSetSpec{
					UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType},
				}
			}),
			expectedStrategy: appsv1.RollingUpdateStatefulSetStrategyType,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sts := DatabaseStatefulSet(tt.mdb, tt.stsOptFunc, zap.S())

			assert.Equal(t, tt.expectedStrategy, sts.Spec.UpdateStrategy.Type)
		})
	}
}

func TestDatabaseStatefulSet_InfraRevisionEnvByDeploymentType(t *testing.T) {
	staticGAAnnotations := map[string]string{architectures.ArchitectureAnnotation: string(architectures.StaticGA)}
	infraRevisionEnv := corev1.EnvVar{
		Name: util.InfraRevisionEnv,
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels['controller-revision-hash']"},
		},
	}

	newReplicaSet := func() mdbv1.MongoDB {
		return *mdbv1.NewReplicaSetBuilder().SetAnnotations(staticGAAnnotations).Build()
	}

	sharded := mdbv1.NewDefaultShardedClusterBuilder().SetAnnotations(staticGAAnnotations).Build()
	// single-cluster StatefulSet construction looks up the member cluster in each tier's ClusterSpecList,
	// which the reconciler normally populates during defaulting.
	for _, componentSpec := range []*mdbv1.ShardedClusterComponentSpec{sharded.Spec.ConfigSrvSpec, sharded.Spec.MongosSpec, sharded.Spec.ShardSpec} {
		componentSpec.ClusterSpecList = mdbv1.ClusterSpecList{
			{ClusterName: multicluster.LegacyCentralClusterName, Members: 3},
		}
	}

	tests := []struct {
		name                      string
		mdb                       mdbv1.MongoDB
		stsOptFunc                func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions
		expectedInfraRevisionEnvs []corev1.EnvVar
	}{
		{
			name:                      "static-ga via annotation replica set",
			mdb:                       newReplicaSet(),
			stsOptFunc:                ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
			expectedInfraRevisionEnvs: []corev1.EnvVar{infraRevisionEnv},
		},
		{
			name:                      "static-ga via operator default replica set",
			mdb:                       *mdbv1.NewReplicaSetBuilder().Build(),
			stsOptFunc:                ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.StaticGA)),
			expectedInfraRevisionEnvs: []corev1.EnvVar{infraRevisionEnv},
		},
		{
			name:       "static-ga standalone",
			mdb:        *mdbv1.NewStandaloneBuilder().SetAnnotations(staticGAAnnotations).Build(),
			stsOptFunc: StandaloneOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
		},
		{
			name:       "static-ga config server",
			mdb:        *sharded,
			stsOptFunc: ConfigServerOptions(sharded.Spec.ConfigSrvSpec, multicluster.LegacyCentralClusterName, GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
		},
		{
			name:       "static-ga mongos",
			mdb:        *sharded,
			stsOptFunc: MongosOptions(sharded.Spec.MongosSpec, multicluster.LegacyCentralClusterName, GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
		},
		{
			name:       "static-ga shard",
			mdb:        *sharded,
			stsOptFunc: ShardOptions(0, sharded.Spec.ShardSpec, multicluster.LegacyCentralClusterName, GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
		},
		{
			name: "static-ga multi-cluster replica set",
			mdb:  newReplicaSet(),
			stsOptFunc: ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic), func(options *DatabaseStatefulSetOptions) {
				options.StsType = MultiReplicaSet
			}),
		},
		{
			name:       "static replica set",
			mdb:        *mdbv1.NewReplicaSetBuilder().SetAnnotations(map[string]string{architectures.ArchitectureAnnotation: string(architectures.Static)}).Build(),
			stsOptFunc: ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
		},
		{
			name:       "non-static replica set",
			mdb:        *mdbv1.NewReplicaSetBuilder().Build(),
			stsOptFunc: ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sts := DatabaseStatefulSet(tt.mdb, tt.stsOptFunc, zap.S())

			var agentInfraRevisionEnvs []corev1.EnvVar
			for _, c := range sts.Spec.Template.Spec.Containers {
				infraRevisionEnvs := envVarsNamed(c.Env, util.InfraRevisionEnv)
				if c.Name == util.AgentContainerName {
					agentInfraRevisionEnvs = infraRevisionEnvs
					continue
				}
				assert.Empty(t, infraRevisionEnvs, "container %q must not get %s", c.Name, util.InfraRevisionEnv)
			}
			assert.ElementsMatch(t, tt.expectedInfraRevisionEnvs, agentInfraRevisionEnvs)
		})
	}
}

func TestHasAgentInfraRevisionEnv(t *testing.T) {
	newStatefulSet := func(containers ...corev1.Container) appsv1.StatefulSet {
		return appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: containers}}}}
	}
	fieldRefEnv := func(name, fieldPath string) corev1.EnvVar {
		return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: fieldPath}}}
	}
	agentContainer := func(envVars ...corev1.EnvVar) corev1.Container {
		return corev1.Container{Name: util.AgentContainerName, Env: envVars}
	}
	const controllerRevisionPath = "metadata.labels['controller-revision-hash']"

	tests := []struct {
		name            string
		sts             appsv1.StatefulSet
		expectedPresent bool
	}{
		{
			name:            "agent with the controller revision fieldRef",
			sts:             newStatefulSet(agentContainer(fieldRefEnv(util.InfraRevisionEnv, controllerRevisionPath))),
			expectedPresent: true,
		},
		{
			name: "agent without the env",
			sts:  newStatefulSet(agentContainer()),
		},
		{
			name: "agent with a literal value",
			sts:  newStatefulSet(agentContainer(corev1.EnvVar{Name: util.InfraRevisionEnv, Value: "rev"})),
		},
		{
			name: "agent with a different field path",
			sts:  newStatefulSet(agentContainer(fieldRefEnv(util.InfraRevisionEnv, "metadata.name"))),
		},
		{
			name: "env on a non-agent container",
			sts:  newStatefulSet(corev1.Container{Name: util.DatabaseContainerName, Env: []corev1.EnvVar{fieldRefEnv(util.InfraRevisionEnv, controllerRevisionPath)}}),
		},
		{
			name: "agent container absent",
			sts:  newStatefulSet(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expectedPresent, HasAgentInfraRevisionEnv(tt.sts))
		})
	}
}

func envVarsNamed(envVars []corev1.EnvVar, name string) []corev1.EnvVar {
	return slices.DeleteFunc(slices.Clone(envVars), func(envVar corev1.EnvVar) bool {
		return envVar.Name != name
	})
}

func TestShardedOptionsResolveExternalAccessPerTier(t *testing.T) {
	perTierConfigSrv := &mdbv1.ExternalAccessConfiguration{ExternalDomain: new("config.example.com")}
	topLevel := &mdbv1.ExternalAccessConfiguration{ExternalDomain: new("top.example.com")}

	newShardedCluster := func(mutate func(spec *mdbv1.MongoDbSpec)) mdbv1.MongoDB {
		sc := mdbv1.NewDefaultShardedClusterBuilder().
			SetName("slaney").
			SetNamespace("test-ns").
			SetShardCountSpec(1).
			SetMongosCountSpec(2).
			Build()
		mutate(&sc.Spec)

		// single-cluster StatefulSet construction looks up the member cluster in each tier's
		// ClusterSpecList, which the reconciler normally populates during defaulting.
		for _, componentSpec := range []*mdbv1.ShardedClusterComponentSpec{sc.Spec.ConfigSrvSpec, sc.Spec.MongosSpec, sc.Spec.ShardSpec} {
			componentSpec.ClusterSpecList = mdbv1.ClusterSpecList{
				{ClusterName: multicluster.LegacyCentralClusterName, Members: 3},
			}
		}

		return *sc
	}

	t.Run("config servers pick up their per-tier configuration in single-cluster", func(t *testing.T) {
		sc := newShardedCluster(func(spec *mdbv1.MongoDbSpec) {
			spec.ConfigSrvSpec.ExternalAccessConfiguration = perTierConfigSrv
		})

		opts := ConfigServerOptions(sc.Spec.ConfigSrvSpec, multicluster.LegacyCentralClusterName)(sc)

		require.NotNil(t, opts.ExternalAccessConfiguration)
		assert.Equal(t, "config.example.com", *opts.ExternalAccessConfiguration.ExternalDomain)
		assert.Equal(t, "$(MDB_POD_NAME).config.example.com", opts.AgentHostnameOverride,
			"a tier with an external domain must advertise its external hostname")
	})

	t.Run("config servers get nothing from the top-level field in single-cluster", func(t *testing.T) {
		sc := newShardedCluster(func(spec *mdbv1.MongoDbSpec) {
			spec.ExternalAccessConfiguration = topLevel
		})

		opts := ConfigServerOptions(sc.Spec.ConfigSrvSpec, multicluster.LegacyCentralClusterName)(sc)

		assert.Nil(t, opts.ExternalAccessConfiguration)
		assert.Empty(t, opts.AgentHostnameOverride)
	})

	t.Run("mongos still honours the top-level field in single-cluster", func(t *testing.T) {
		sc := newShardedCluster(func(spec *mdbv1.MongoDbSpec) {
			spec.ExternalAccessConfiguration = topLevel
		})

		opts := MongosOptions(sc.Spec.MongosSpec, multicluster.LegacyCentralClusterName)(sc)

		require.NotNil(t, opts.ExternalAccessConfiguration)
		assert.Equal(t, "top.example.com", *opts.ExternalAccessConfiguration.ExternalDomain)
		assert.Equal(t, "$(MDB_POD_NAME).top.example.com", opts.AgentHostnameOverride)
	})

	t.Run("shards get nothing when nothing is configured", func(t *testing.T) {
		sc := newShardedCluster(func(spec *mdbv1.MongoDbSpec) {})

		opts := ShardOptions(0, sc.Spec.ShardSpec, multicluster.LegacyCentralClusterName)(sc)

		assert.Nil(t, opts.ExternalAccessConfiguration)
		assert.Empty(t, opts.AgentHostnameOverride)
	})
}

func TestReplicaSetOptionsCarryTopLevelExternalAccess(t *testing.T) {
	topLevel := &mdbv1.ExternalAccessConfiguration{ExternalDomain: new("rs.example.com")}
	rs := mdbv1.NewReplicaSetBuilder().SetName("rs").SetNamespace("test-ns").SetMembers(3).Build()
	rs.Spec.ExternalAccessConfiguration = topLevel

	opts := ReplicaSetOptions()(*rs)

	require.NotNil(t, opts.ExternalAccessConfiguration)
	assert.Equal(t, "rs.example.com", *opts.ExternalAccessConfiguration.ExternalDomain)
	// An external domain means processes advertise their external hostname.
	assert.Equal(t, "$(MDB_POD_NAME).rs.example.com", opts.AgentHostnameOverride)
}

// The generated hostnames must stay equal to what the operator registers in the automation config,
// so they are pinned to the pkg/dns functions that build those.
func TestAgentHostnameOverrideMatchesDNS(t *testing.T) {
	const (
		namespace = "ns"
		podNum    = 1
	)
	expand := func(hostname, podName string) string {
		return strings.ReplaceAll(hostname, "$("+PodNameEnv+")", podName)
	}
	domain := "example.com"

	for _, clusterDomain := range []string{"", "custom.local", ".custom.local"} {
		t.Run("multi-cluster service "+clusterDomain, func(t *testing.T) {
			podName := dns.GetMultiPodName("my-rs", 0, podNum)
			assert.Equal(t, dns.GetMultiServiceFQDN("my-rs", namespace, 0, podNum, clusterDomain),
				expand(AgentHostnameOverride(nil, true, namespace, clusterDomain), podName))
		})
	}
	t.Run("multi-cluster external domain", func(t *testing.T) {
		podName := dns.GetMultiPodName("my-rs", 0, podNum)
		assert.Equal(t, dns.GetMultiClusterPodServiceFQDN("my-rs", namespace, 0, &domain, podNum, ""),
			expand(AgentHostnameOverride(&domain, true, namespace, ""), podName))
	})
	t.Run("multi-cluster empty external domain", func(t *testing.T) {
		podName := dns.GetMultiPodName("my-rs", 0, podNum)
		empty := ""
		assert.Equal(t, dns.GetMultiClusterPodServiceFQDN("my-rs", namespace, 0, &empty, podNum, ""),
			expand(AgentHostnameOverride(&empty, true, namespace, ""), podName))
	})
	t.Run("single cluster external domain", func(t *testing.T) {
		podName := dns.GetPodName("my-rs", podNum)
		assert.Equal(t, dns.GetPodFQDN(podName, "", namespace, "", &domain),
			expand(AgentHostnameOverride(&domain, false, namespace, ""), podName))
	})
}

func TestAgentHostnameOverride(t *testing.T) {
	for _, tc := range []struct {
		name           string
		externalDomain *string
		multiCluster   bool
		clusterDomain  string
		expected       string
	}{
		{name: "single cluster keeps the pod hostname"},
		{name: "single cluster empty external domain", externalDomain: new("")},
		{name: "single cluster external domain", externalDomain: new("example.com"), expected: "$(MDB_POD_NAME).example.com"},
		{name: "multi-cluster default domain", multiCluster: true, expected: "$(MDB_POD_NAME)-svc.ns.svc.cluster.local"},
		{name: "multi-cluster custom domain", multiCluster: true, clusterDomain: ".custom.local", expected: "$(MDB_POD_NAME)-svc.ns.svc.custom.local"},
		{name: "multi-cluster external domain", externalDomain: new("example.com"), multiCluster: true, expected: "$(MDB_POD_NAME).example.com"},
		{name: "multi-cluster empty external domain matches pkg/dns", externalDomain: new(""), multiCluster: true, expected: "$(MDB_POD_NAME)."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, AgentHostnameOverride(tc.externalDomain, tc.multiCluster, "ns", tc.clusterDomain))
		})
	}
}

func TestReplicaSetStatefulSetStripsOwnerLabels(t *testing.T) {
	labels := map[string]string{"app": "demo", util.MongoDBMultiClusterResourceOwnerLabel: "spoofed-mdbm"}
	rs := mdbv1.NewReplicaSetBuilder().SetName("rs").SetNamespace("test-ns").SetMembers(3).Build()
	rs.Labels = labels

	opts := ReplicaSetOptions(GetPodEnvOptions())(*rs)
	opts.StsLabels = rs.GetOwnerLabels()
	sts := DatabaseStatefulSet(*rs, func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions { return opts }, zap.S())

	assert.Equal(t, "demo", sts.Labels["app"], "non-reserved user label must survive")
	assert.NotContains(t, sts.Labels, util.MongoDBMultiClusterResourceOwnerLabel, "spoofed participant key must be stripped")

	ownerLabels := rs.GetOwnerLabels()
	require.NotEmpty(t, ownerLabels)
	for k, v := range ownerLabels {
		assert.Equal(t, v, sts.Labels[k], "owner label %s applied via StsLabels must be present", k)
	}
}

// TestStandaloneOptionsCarryTopLevelExternalAccess guards against the external service of a standalone
// being deleted on the next reconciliation: create.DatabaseInKubernetes creates or deletes it based on
// DatabaseStatefulSetOptions.ExternalAccessConfiguration, so StandaloneOptions has to populate it.
func TestStandaloneOptionsCarryTopLevelExternalAccess(t *testing.T) {
	st := mdbv1.NewStandaloneBuilder().SetName("st").SetNamespace("test-ns").Build()
	st.Spec.ExternalAccessConfiguration = &mdbv1.ExternalAccessConfiguration{ExternalDomain: new("st.example.com")}

	opts := StandaloneOptions()(*st)

	require.NotNil(t, opts.ExternalAccessConfiguration)
	assert.Equal(t, "st.example.com", *opts.ExternalAccessConfiguration.ExternalDomain)
}

func TestStandaloneOptionsWithoutExternalAccess(t *testing.T) {
	st := mdbv1.NewStandaloneBuilder().SetName("st").SetNamespace("test-ns").Build()

	opts := StandaloneOptions()(*st)

	assert.Nil(t, opts.ExternalAccessConfiguration)
}

func TestStaticAgentLauncherLinksLibOnlyForLegacyStatic(t *testing.T) {
	for _, arch := range []architectures.DefaultArchitecture{architectures.Static, architectures.StaticGA} {
		t.Run(string(arch), func(t *testing.T) {
			sts := proxyTestStatefulSet(nil, arch)
			agent := AgentContainer(sts)
			require.NotNil(t, agent)
			require.Len(t, agent.Command, 3)
			assert.Equal(t, []string{"/bin/bash", "-c"}, agent.Command[:2])
			assert.Empty(t, agent.Args)
			link := "ln -sf /mnt/init-database/scripts/agent-launcher-lib.sh /opt/scripts/agent-launcher-lib.sh && "
			assert.Contains(t, agent.Command[2], "exec /mnt/init-database/scripts/agent-launcher.sh")
			if arch == architectures.Static {
				assert.Contains(t, agent.Command[2], link+"exec ")
			} else {
				assert.NotContains(t, agent.Command[2], "ln -sf ")
			}
		})
	}
}

func TestDatabaseLauncherSettingsPath(t *testing.T) {
	script, err := os.ReadFile("../../../docker/mongodb-kubernetes-init-database/content/agent-launcher.sh")
	require.NoError(t, err)
	assert.Contains(t, string(script), "agentOpts=(-f "+path.Join(util.AgentSettingsPath, util.AgentSettingsFileName)+")")
}

// The non-static architecture execs the launcher script directly, so its command has no bash wrapper.
func TestNonStaticAgentContainerRunsLauncherDirectly(t *testing.T) {
	mdb := mdbv1.NewReplicaSetBuilder().Build()
	sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), WithDefaultArchitecture(architectures.NonStatic)), zap.S())

	agent := AgentContainer(sts)
	require.NotNil(t, agent)
	assert.Equal(t, []string{"/opt/scripts/agent-launcher.sh"}, agent.Command)
}

func TestApplyAgentSettingsHashTracksCredential(t *testing.T) {
	mdb := mdbv1.NewReplicaSetBuilder().Build()
	build := func(credentialHash string) string {
		sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions(), func(opts *DatabaseStatefulSetOptions) {
			opts.AgentCredentialHash = credentialHash
		}), zap.S())
		agent := AgentContainer(sts)
		require.NotNil(t, agent)
		assert.Contains(t, agent.VolumeMounts, corev1.VolumeMount{Name: util.AgentSettingsVolume, MountPath: util.AgentSettingsPath, ReadOnly: true})
		return sts.Spec.Template.Annotations[util.AgentSettingsHash]
	}
	assert.Len(t, build("one"), 64)
	assert.Equal(t, build("one"), build("one"))
	assert.NotEqual(t, build("one"), build("two"), "rotating the key must roll the pods")
}

func TestMountAgentAPIKeySecretWithVaultBackend(t *testing.T) {
	t.Setenv("SECRET_BACKEND", "VAULT_BACKEND")
	mdb := mdbv1.NewReplicaSetBuilder().Build()
	tests := map[string]struct {
		vaultInjects  bool
		expectedMount bool
	}{
		"Vault injects the key, so no Kubernetes Secret volume":              {vaultInjects: true, expectedMount: false},
		"member clusters without a Vault client mount the Kubernetes Secret": {vaultInjects: false, expectedMount: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(
				func(opts *DatabaseStatefulSetOptions) { opts.PodVars = &env.PodEnvVars{ProjectID: "abcd"} },
				func(opts *DatabaseStatefulSetOptions) { opts.VaultInjectsAgentAPIKey = test.vaultInjects },
			), zap.S())
			assert.Equal(t, test.expectedMount, MountedAgentAPIKeySecretName(sts) != "")
		})
	}
}

func TestAgentSettingsSourceReadsMountedAPIKeyMatchesTheFullSettings(t *testing.T) {
	parameters := map[string]mdbv1.StartupParameters{
		"no customer parameters": nil,
		"empty raw key":          {"mmsApiKey": ""},
		"raw key":                {"mmsApiKey": "x"},
		"customer command":       {"mmsApiKeyExec": "cmd"},
		"empty customer command": {"mmsApiKeyExec": ""},
		"empty base url":         {"mmsBaseUrl": ""},
		"base url":               {"mmsBaseUrl": "https://om.example.com"},
		"dashed empty raw key":   {"-mmsApiKey": ""},
	}

	mountedFromFullSettings := func(config *mdbv1.AgentConfig, baseURL string) bool {
		opts := DatabaseStatefulSetOptions{AgentConfig: config, PodVars: &env.PodEnvVars{BaseURL: baseURL}}
		return databaseAgentSettings(opts, agentRuntime{})["mmsApiKeyExec"] == agentAPIKeyExecCommand()
	}

	for name, startupParameters := range parameters {
		for _, baseURL := range []string{"", "https://om.example.com", "https://om.example.com/", "/"} {
			t.Run(name+" baseURL="+baseURL, func(t *testing.T) {
				config := &mdbv1.AgentConfig{StartupParameters: startupParameters}

				assert.Equal(t, mountedFromFullSettings(config, baseURL), AgentSettingsSource{Config: config}.ReadsMountedAPIKey(baseURL))
				assert.Equal(t, mountedFromFullSettings(nil, baseURL), AgentSettingsSource{}.ReadsMountedAPIKey(baseURL), "a nil agent config must not change the answer")
			})
		}
	}
}

func TestAgentSettingsSourceAPIKeyOverride(t *testing.T) {
	tests := map[string]struct {
		config           *mdbv1.AgentConfig
		expectedKey      string
		expectedOverride bool
	}{
		"no agent config":                {config: nil},
		"empty raw key":                  {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"mmsApiKey": ""}}},
		"raw key":                        {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"mmsApiKey": "customer-key"}}, expectedKey: "customer-key", expectedOverride: true},
		"customer command reads the key": {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"mmsApiKey": "customer-key", "mmsApiKeyExec": "cat /custom/key"}}},
		"dashed raw key":                 {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"-mmsApiKey": "customer-key"}}, expectedKey: "customer-key", expectedOverride: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			key, override := AgentSettingsSource{Config: test.config}.APIKeyOverride()

			assert.Equal(t, test.expectedKey, key)
			assert.Equal(t, test.expectedOverride, override)
		})
	}
}

func TestAgentSettingsSourceCustomerAPIKeyExec(t *testing.T) {
	tests := map[string]struct {
		config       *mdbv1.AgentConfig
		expectedExec string
	}{
		"no agent config":         {config: nil},
		"no startup options":      {config: &mdbv1.AgentConfig{}},
		"empty command":           {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"mmsApiKeyExec": ""}}},
		"customer command":        {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"mmsApiKeyExec": "cat /custom/key"}}, expectedExec: "cat /custom/key"},
		"dashed customer command": {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"-mmsApiKeyExec": "cat /custom/key"}}, expectedExec: "cat /custom/key"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.expectedExec, AgentSettingsSource{Config: test.config}.CustomerAPIKeyExec())
		})
	}
}

func TestAgentSettingsSourceReadsCredential(t *testing.T) {
	const omURL = "https://om.example.com"
	tests := map[string]struct {
		config           *mdbv1.AgentConfig
		baseURL          string
		expectedReadsKey bool
	}{
		"no agent config and no base URL":      {},
		"no agent config and a base URL":       {baseURL: omURL, expectedReadsKey: true},
		"customer URL without a base URL":      {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"mmsBaseUrl": "https://customer.example.com"}}, expectedReadsKey: true},
		"dashed customer URL":                  {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"-mmsBaseUrl": "https://customer.example.com"}}, expectedReadsKey: true},
		"empty customer URL beats a base URL":  {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"mmsBaseUrl": ""}}, baseURL: omURL},
		"customer URL beats a base URL":        {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"mmsBaseUrl": "https://customer.example.com"}}, baseURL: omURL, expectedReadsKey: true},
		"unrelated startup options":            {config: &mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"logLevel": "DEBUG"}}, baseURL: omURL, expectedReadsKey: true},
		"a slash-only base URL is not trimmed": {baseURL: "/", expectedReadsKey: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.expectedReadsKey, AgentSettingsSource{Config: test.config}.ReadsCredential(test.baseURL))
		})
	}
}

func TestDatabaseAgentSettingsSourceMatchesConstructors(t *testing.T) {
	customerPodTemplate := &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Hostname: "customer-host"}}

	replicaSetWithTemplate := mdbv1.NewReplicaSetBuilder().Build()
	replicaSetWithTemplate.Spec.PodSpec.PodTemplateWrapper.PodTemplate = customerPodTemplate
	standaloneWithTemplate := mdbv1.NewStandaloneBuilder().Build()
	standaloneWithTemplate.Spec.PodSpec.PodTemplateWrapper.PodTemplate = customerPodTemplate

	tests := map[string]struct {
		mdb   mdbv1.MongoDB
		build func(mdbv1.MongoDB) DatabaseStatefulSetOptions
	}{
		"standalone without pod template": {
			mdb:   *mdbv1.NewStandaloneBuilder().Build(),
			build: func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions { return StandaloneOptions()(mdb) },
		},
		"standalone with pod template": {
			mdb:   *standaloneWithTemplate,
			build: func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions { return StandaloneOptions()(mdb) },
		},
		"replicaset without pod template": {
			mdb:   *mdbv1.NewReplicaSetBuilder().Build(),
			build: func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions { return ReplicaSetOptions()(mdb) },
		},
		"replicaset with pod template": {
			mdb:   *replicaSetWithTemplate,
			build: func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions { return ReplicaSetOptions()(mdb) },
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			source := DatabaseAgentSettingsSource(test.mdb)
			opts := test.build(test.mdb)

			assert.Equal(t, &test.mdb.Spec.Agent, source.Config)
			assert.Equal(t, opts.AgentConfig, source.Config)
			assert.Equal(t, opts.StatefulSetSpecOverride, source.Override)
			assert.Equal(t, opts.AgentSettingsSource(), source)
		})
	}
}

func TestShardedAgentSettingsSourceMatchesConstructors(t *testing.T) {
	sc := mdbv1.NewClusterBuilder().Build()
	kubeClient, _ := mock.NewDefaultFakeClient(sc)
	shardSpec, memberCluster := createShardSpecAndDefaultCluster(kubeClient, sc)
	configSrvSpec := createConfigSrvSpec(sc)
	mongosSpec := createMongosSpec(sc)

	tests := map[string]struct {
		spec  *mdbv1.ShardedClusterComponentSpec
		build func(spec *mdbv1.ShardedClusterComponentSpec) func(mdbv1.MongoDB) DatabaseStatefulSetOptions
	}{
		"shard": {
			spec: shardSpec,
			build: func(spec *mdbv1.ShardedClusterComponentSpec) func(mdbv1.MongoDB) DatabaseStatefulSetOptions {
				return ShardOptions(0, spec, memberCluster.Name)
			},
		},
		"config server": {
			spec: configSrvSpec,
			build: func(spec *mdbv1.ShardedClusterComponentSpec) func(mdbv1.MongoDB) DatabaseStatefulSetOptions {
				return ConfigServerOptions(spec, memberCluster.Name)
			},
		},
		"mongos": {
			spec: mongosSpec,
			build: func(spec *mdbv1.ShardedClusterComponentSpec) func(mdbv1.MongoDB) DatabaseStatefulSetOptions {
				return MongosOptions(spec, memberCluster.Name)
			},
		},
	}

	for name, test := range tests {
		t.Run(name+" without cluster statefulset override", func(t *testing.T) {
			source := ShardedAgentSettingsSource(test.spec, memberCluster.Name)
			opts := test.build(test.spec)(*sc)

			assert.Equal(t, test.spec.GetAgentConfig(), source.Config)
			assert.Equal(t, opts.AgentConfig, source.Config)
			assert.Nil(t, source.Override)
			assert.Equal(t, opts.StatefulSetSpecOverride, source.Override)
		})

		t.Run(name+" with cluster statefulset override", func(t *testing.T) {
			override := appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Hostname: "member-cluster-host"}}}
			spec := test.spec.DeepCopy()
			spec.ClusterSpecList[0].StatefulSetConfiguration = &v1.StatefulSetConfiguration{SpecWrapper: v1.StatefulSetSpecWrapper{Spec: override}}

			source := ShardedAgentSettingsSource(spec, memberCluster.Name)
			opts := test.build(spec)(*sc)

			assert.Equal(t, &override, source.Override)
			assert.Equal(t, opts.StatefulSetSpecOverride, source.Override)
		})
	}
}

func TestAgentAPIKeyOverrideUsesGeneratedVaultSecret(t *testing.T) {
	t.Setenv("SECRET_BACKEND", "VAULT_BACKEND")
	mdb := mdbv1.NewReplicaSetBuilder().SetAgentConfig(mdbv1.AgentConfig{StartupParameters: mdbv1.StartupParameters{"mmsApiKey": "customer-api-key"}}).Build()
	sts := DatabaseStatefulSet(*mdb, ReplicaSetOptions(GetPodEnvOptions()), zap.S())
	assert.True(t, strings.HasSuffix(sts.Spec.Template.Annotations["vault.hashicorp.com/agent-inject-secret-agentApiKey"], "/"+AgentAPIKeyOverrideSecretName(sts.Name)))
	assert.NotContains(t, fmt.Sprint(sts.Spec.Template), "customer-api-key")
}

// TestDatabaseStatefulSetRollsOnManagedCABundleChange checks that the managed CA bundle hashes are
// on the pod template: a running member keeps the TLS client state it built with the bundle it
// loaded, so a widened or pruned bundle must replace the members. A bundle the members do not mount
// must not roll them.
func TestDatabaseStatefulSetRollsOnManagedCABundleChange(t *testing.T) {
	rs := mdbv1.NewReplicaSetBuilder().SetName("rs").SetNamespace("test-ns").SetMembers(3).Build()
	build := func(serverHash, clientHash string) appsv1.StatefulSet {
		opts := ReplicaSetOptions(GetPodEnvOptions())(*rs)
		opts.ManagedServerCABundleHash = serverHash
		opts.ManagedClientCABundleHash = clientHash
		return DatabaseStatefulSet(*rs, func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions { return opts }, zap.S())
	}

	before := build("server-one", "")
	widened := build("server-two", "")
	assert.Equal(t, "server-one", before.Spec.Template.Annotations[ManagedServerCABundleHashAnnotation])
	assert.Equal(t, "server-two", widened.Spec.Template.Annotations[ManagedServerCABundleHashAnnotation])
	assert.NotEqual(t, before.Spec.Template, widened.Spec.Template,
		"a widened server bundle must change the pod template and roll the members")
	assert.NotContains(t, before.Spec.Template.Annotations, ManagedClientCABundleHashAnnotation)

	withClient := build("server-one", "client-one")
	assert.Equal(t, "client-one", withClient.Spec.Template.Annotations[ManagedClientCABundleHashAnnotation])
	assert.NotContains(t, build("server-one", "").Spec.Template.Annotations, ManagedClientCABundleHashAnnotation,
		"without client certificates the client bundle is not mounted and must not roll the members")

	unmanaged := DatabaseStatefulSet(*rs, ReplicaSetOptions(GetPodEnvOptions()), zap.S())
	assert.NotContains(t, unmanaged.Spec.Template.Annotations, ManagedServerCABundleHashAnnotation,
		"unmanaged TLS must not annotate or roll the members")
	assert.NotContains(t, unmanaged.Spec.Template.Annotations, ManagedClientCABundleHashAnnotation)

	// A user pod template annotation must not be able to disable the rollout the bundle requires.
	rsWithOverride := rs.DeepCopy()
	rsWithOverride.Spec.PodSpec.PodTemplateWrapper.PodTemplate = &corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			ManagedServerCABundleHashAnnotation: "user-value",
			ManagedClientCABundleHashAnnotation: "user-value",
		}},
	}
	opts := ReplicaSetOptions(GetPodEnvOptions())(*rsWithOverride)
	opts.ManagedServerCABundleHash = "server-one"
	opts.ManagedClientCABundleHash = "client-one"
	overridden := DatabaseStatefulSet(*rsWithOverride, func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions { return opts }, zap.S())
	assert.Equal(t, "server-one", overridden.Spec.Template.Annotations[ManagedServerCABundleHashAnnotation])
	assert.Equal(t, "client-one", overridden.Spec.Template.Annotations[ManagedClientCABundleHashAnnotation])
}

// TestShardedComponentStatefulSetsRollOnManagedCABundleChange checks that every sharded component
// gets the managed CA bundle hashes on its pod template. The bundle is shared by the whole resource,
// so a widened or pruned bundle has to roll mongos, the config servers and every shard.
func TestShardedComponentStatefulSetsRollOnManagedCABundleChange(t *testing.T) {
	sc := mdbv1.NewClusterBuilder().Build()
	kubeClient, _ := mock.NewDefaultFakeClient(sc)
	shardSpec, memberCluster := createShardSpecAndDefaultCluster(kubeClient, sc)
	configServerSpec := createConfigSrvSpec(sc)
	mongosSpec := createMongosSpec(sc)

	components := map[string]func(...func(*DatabaseStatefulSetOptions)) func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions{
		"shard": func(extra ...func(*DatabaseStatefulSetOptions)) func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
			return ShardOptions(0, shardSpec, memberCluster.Name, extra...)
		},
		"config": func(extra ...func(*DatabaseStatefulSetOptions)) func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
			return ConfigServerOptions(configServerSpec, memberCluster.Name, extra...)
		},
		"mongos": func(extra ...func(*DatabaseStatefulSetOptions)) func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
			return MongosOptions(mongosSpec, memberCluster.Name, extra...)
		},
	}
	for name, options := range components {
		t.Run(name, func(t *testing.T) {
			sts := DatabaseStatefulSet(*sc, options(
				func(opts *DatabaseStatefulSetOptions) { opts.PodVars = defaultPodVars() },
				func(opts *DatabaseStatefulSetOptions) { opts.ManagedServerCABundleHash = "server-hash" },
				func(opts *DatabaseStatefulSetOptions) { opts.ManagedClientCABundleHash = "client-hash" },
			), zap.S())
			assert.Equal(t, "server-hash", sts.Spec.Template.Annotations[ManagedServerCABundleHashAnnotation])
			assert.Equal(t, "client-hash", sts.Spec.Template.Annotations[ManagedClientCABundleHashAnnotation])
		})
	}
}
