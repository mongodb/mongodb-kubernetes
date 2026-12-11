package construct

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/types"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	"github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/pkg/readiness/config"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/container"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/persistentvolumeclaim"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/podtemplatespec"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/probes"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/resourcerequirements"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/scale"
)

// MCO only
const (
	VersionUpgradeHookImageEnv   = "VERSION_UPGRADE_HOOK_IMAGE"
	ReadinessProbeImageEnv       = "READINESS_PROBE_IMAGE"
	MongoDBCommunityImageTypeEnv = "MDB_COMMUNITY_IMAGE_TYPE"
	MongodbCommunityImageEnv     = "MDB_COMMUNITY_IMAGE"
	MongodbCommunityRepoUrlEnv   = "MDB_COMMUNITY_REPO_URL"
)

const (
	AgentName   = "mongodb-agent"
	MongodbName = "mongod"

	DefaultImageType = "ubi8"

	versionUpgradeHookName            = "mongod-posthook"
	ReadinessProbeContainerName       = "mongodb-agent-readinessprobe"
	readinessProbePath                = "/opt/scripts/readinessprobe"
	agentHealthStatusFilePathEnv      = "AGENT_STATUS_FILEPATH"
	clusterFilePath                   = "/var/lib/automation/config/cluster-config.json"
	mongodbDatabaseServiceAccountName = "mongodb-kubernetes-appdb"
	agentHealthStatusFilePathValue    = "/var/log/mongodb-mms-automation/healthstatus/agent-health-status.json"

	headlessAgentEnv           = "HEADLESS_AGENT"
	podNamespaceEnv            = "POD_NAMESPACE"
	automationConfigEnv        = "AUTOMATION_CONFIG_MAP"
	MongoDBAssumeEnterpriseEnv = "MDB_ASSUME_ENTERPRISE"

	automationMongodConfFileName = "automation-mongod.conf"
	keyfileFilePath              = "/var/lib/mongodb-mms-automation/authentication/keyfile"

	MongodbUserCommand = `current_uid=$(id -u)
declare -r current_uid
if ! grep -q "${current_uid}" /etc/passwd ; then
sed -e "s/^mongodb:/builder:/" /etc/passwd > /tmp/passwd
echo "mongodb:x:$(id -u):$(id -g):,,,:/:/bin/bash" >> /tmp/passwd
export NSS_WRAPPER_PASSWD=/tmp/passwd
export LD_PRELOAD=libnss_wrapper.so
export NSS_WRAPPER_GROUP=/etc/group
fi
`
)

// MongoDBStatefulSetOwner is an interface which any resource which generates a MongoDB StatefulSet should implement.
type MongoDBStatefulSetOwner interface {
	// ServiceName returns the name of the K8S service the operator will create.
	ServiceName() string
	// GetName returns the name of the resource.
	GetName() string
	// GetNamespace returns the namespace the resource is defined in.
	GetNamespace() string
	// GetMongoDBVersion returns the version of MongoDB to be used for this resource.
	GetMongoDBVersion() string
	// AutomationConfigSecretName returns the name of the secret which will contain the automation config.
	AutomationConfigSecretName() string
	// GetUpdateStrategyType returns the UpdateStrategyType of the statefulset.
	GetUpdateStrategyType() appsv1.StatefulSetUpdateStrategyType
	// HasSeparateDataAndLogsVolumes returns whether or not the volumes for data and logs would need to be different.
	HasSeparateDataAndLogsVolumes() bool
	// GetAgentKeyfileSecretNamespacedName returns the NamespacedName of the secret which stores the keyfile for the agent.
	GetAgentKeyfileSecretNamespacedName() types.NamespacedName
	// DataVolumeName returns the name that the data volume should have.
	DataVolumeName() string
	// LogsVolumeName returns the name that the data volume should have.
	LogsVolumeName() string
	// GetAgentLogLevel returns the log level for the MongoDB automation agent.
	GetAgentLogLevel() v1.LogLevel
	// GetAgentLogFile returns the log file for the MongoDB automation agent.
	GetAgentLogFile() string
	// GetAgentMaxLogFileDurationHours returns the number of hours after which the log file should be rolled.
	GetAgentMaxLogFileDurationHours() int

	// GetMongodConfiguration returns the MongoDB configuration for each member.
	GetMongodConfiguration() v1.MongodConfiguration

	// NeedsAutomationConfigVolume returns whether the statefulset needs to have a volume for the automationconfig.
	NeedsAutomationConfigVolume() bool
}

// BuildMongoDBReplicaSetStatefulSetModificationFunction builds the parts of the replica set that are common between every resource that implements
// MongoDBStatefulSetOwner.
// It doesn't configure TLS or additional containers/env vars that the statefulset might need.
func BuildMongoDBReplicaSetStatefulSetModificationFunction(mdb MongoDBStatefulSetOwner, scaler scale.ReplicaSetScaler, mongodbImage, agentImage, versionUpgradeHookImage, readinessProbeImage string) statefulset.Modification {
	labels := map[string]string{
		"app": mdb.ServiceName(),
	}

	// the health status volume is required in both agent and mongod pods.
	// the mongod requires it to determine if an upgrade is happening and needs to kill the pod
	// to prevent agent deadlock
	healthStatusVolume := statefulset.CreateVolumeFromEmptyDir("healthstatus")
	agentHealthStatusVolumeMount := statefulset.CreateVolumeMount(healthStatusVolume.Name, "/var/log/mongodb-mms-automation/healthstatus")
	mongodHealthStatusVolumeMount := statefulset.CreateVolumeMount(healthStatusVolume.Name, "/healthstatus")

	hooksVolume := corev1.Volume{}
	scriptsVolume := corev1.Volume{}

	// tmp volume is required by the mongodb-agent and mongod
	tmpVolume := statefulset.CreateVolumeFromEmptyDir("tmp")
	tmpVolumeMount := statefulset.CreateVolumeMount(tmpVolume.Name, "/tmp", statefulset.WithReadOnly(false))

	keyFileNsName := mdb.GetAgentKeyfileSecretNamespacedName()
	keyFileVolume := statefulset.CreateVolumeFromEmptyDir(keyFileNsName.Name)
	keyFileVolumeVolumeMount := statefulset.CreateVolumeMount(keyFileVolume.Name, "/var/lib/mongodb-mms-automation/authentication", statefulset.WithReadOnly(false))
	keyFileVolumeVolumeMountMongod := statefulset.CreateVolumeMount(keyFileVolume.Name, "/var/lib/mongodb-mms-automation/authentication", statefulset.WithReadOnly(false))

	agentSettingsVolume := statefulset.CreateVolumeFromConfigMap(util.AgentSettingsVolume, AgentSettingsConfigMapName(mdb.GetName()))
	agentSettingsVolumeMount := statefulset.CreateVolumeMount(agentSettingsVolume.Name, util.AgentSettingsPath, statefulset.WithReadOnly(true))

	mongodbAgentVolumeMounts := []corev1.VolumeMount{agentHealthStatusVolumeMount, keyFileVolumeVolumeMount, tmpVolumeMount, agentSettingsVolumeMount}

	automationConfigVolumeFunc := podtemplatespec.NOOP()
	if mdb.NeedsAutomationConfigVolume() {
		automationConfigVolume := statefulset.CreateVolumeFromSecret("automation-config", mdb.AutomationConfigSecretName())
		automationConfigVolumeFunc = podtemplatespec.WithVolume(automationConfigVolume)
		automationConfigVolumeMount := statefulset.CreateVolumeMount(automationConfigVolume.Name, "/var/lib/automation/config", statefulset.WithReadOnly(true))
		mongodbAgentVolumeMounts = append(mongodbAgentVolumeMounts, automationConfigVolumeMount)
	}
	mongodVolumeMounts := []corev1.VolumeMount{mongodHealthStatusVolumeMount, keyFileVolumeVolumeMountMongod, tmpVolumeMount}

	hooksVolume = statefulset.CreateVolumeFromEmptyDir("hooks")
	hooksVolumeMount := statefulset.CreateVolumeMount(hooksVolume.Name, "/hooks", statefulset.WithReadOnly(false))
	scriptsVolume = statefulset.CreateVolumeFromEmptyDir("agent-scripts")
	scriptsVolumeMount := statefulset.CreateVolumeMount(scriptsVolume.Name, "/opt/scripts", statefulset.WithReadOnly(false))

	scriptsVolumeMod := podtemplatespec.WithVolume(scriptsVolume)
	hooksVolumeMod := podtemplatespec.WithVolume(hooksVolume)

	mongodVolumeMounts = append(mongodVolumeMounts, hooksVolumeMount)
	mongodbAgentVolumeMounts = append(mongodbAgentVolumeMounts, scriptsVolumeMount)
	upgradeInitContainer := podtemplatespec.WithInitContainer(versionUpgradeHookName, versionUpgradeHookInit([]corev1.VolumeMount{hooksVolumeMount}, versionUpgradeHookImage))
	readinessInitContainer := podtemplatespec.WithInitContainer(ReadinessProbeContainerName, readinessProbeInit([]corev1.VolumeMount{scriptsVolumeMount}, readinessProbeImage))

	dataVolumeClaim := statefulset.NOOP()
	logVolumeClaim := statefulset.NOOP()
	singleModeVolumeClaim := func(s *appsv1.StatefulSet) {}
	if mdb.HasSeparateDataAndLogsVolumes() {
		logVolumeMount := statefulset.CreateVolumeMount(mdb.LogsVolumeName(), automationconfig.DefaultAgentLogPath)
		dataVolumeMount := statefulset.CreateVolumeMount(mdb.DataVolumeName(), mdb.GetMongodConfiguration().GetDBDataDir())
		dataVolumeClaim = statefulset.WithVolumeClaim(mdb.DataVolumeName(), dataPvc(mdb.DataVolumeName()))
		logVolumeClaim = statefulset.WithVolumeClaim(mdb.LogsVolumeName(), logsPvc(mdb.LogsVolumeName()))
		mongodbAgentVolumeMounts = append(mongodbAgentVolumeMounts, dataVolumeMount, logVolumeMount)
		mongodVolumeMounts = append(mongodVolumeMounts, dataVolumeMount, logVolumeMount)
	} else {
		mounts := []corev1.VolumeMount{
			statefulset.CreateVolumeMount(mdb.DataVolumeName(), mdb.GetMongodConfiguration().GetDBDataDir(), statefulset.WithSubPath("data")),
			statefulset.CreateVolumeMount(mdb.DataVolumeName(), automationconfig.DefaultAgentLogPath, statefulset.WithSubPath("logs")),
		}
		mongodbAgentVolumeMounts = append(mongodbAgentVolumeMounts, mounts...)
		mongodVolumeMounts = append(mongodVolumeMounts, mounts...)
		singleModeVolumeClaim = statefulset.WithVolumeClaim(mdb.DataVolumeName(), dataPvc(mdb.DataVolumeName()))
	}

	podSecurityContext, _ := podtemplatespec.WithDefaultSecurityContextsModifications()

	// The agent reads the settings file only at startup, so a change to it must roll the Pods.
	agentSettingsHash := fmt.Sprintf("%x", sha256.Sum256([]byte(AgentSettings(mdb))))

	return statefulset.Apply(
		statefulset.WithName(mdb.GetName()),
		statefulset.WithNamespace(mdb.GetNamespace()),
		statefulset.WithServiceName(mdb.ServiceName()),
		statefulset.WithLabels(labels),
		statefulset.WithMatchLabels(labels),
		statefulset.WithReplicas(scale.ReplicasThisReconciliation(scaler)),
		statefulset.WithUpdateStrategyType(mdb.GetUpdateStrategyType()),
		dataVolumeClaim,
		logVolumeClaim,
		singleModeVolumeClaim,
		statefulset.WithPodSpecTemplate(
			podtemplatespec.Apply(
				podSecurityContext,
				podtemplatespec.WithPodLabels(labels),
				podtemplatespec.WithAnnotations(map[string]string{util.AgentSettingsHash: agentSettingsHash}),
				podtemplatespec.WithVolume(healthStatusVolume),
				podtemplatespec.WithVolume(agentSettingsVolume),
				automationConfigVolumeFunc,
				hooksVolumeMod,
				scriptsVolumeMod,
				podtemplatespec.WithVolume(tmpVolume),
				podtemplatespec.WithVolume(keyFileVolume),
				podtemplatespec.WithServiceAccount(mongodbDatabaseServiceAccountName),
				podtemplatespec.WithContainer(AgentName, mongodbAgentContainer(mdb.AutomationConfigSecretName(), mongodbAgentVolumeMounts, agentImage)),
				podtemplatespec.WithContainer(MongodbName, mongodbContainer(mongodbImage, mongodVolumeMounts, mdb.GetMongodConfiguration(), false)),
				upgradeInitContainer,
				readinessInitContainer,
			),
		))
}

// AgentSettingsConfigMapName returns the name of the ConfigMap that holds the agent settings file.
func AgentSettingsConfigMapName(name string) string {
	return name + "-agent-settings"
}

// AgentSettings renders the agent settings file for the given resource.
func AgentSettings(mdb MongoDBStatefulSetOwner) string {
	logLevel := v1.LogLevelInfo
	if mdb.GetAgentLogLevel() != "" {
		logLevel = mdb.GetAgentLogLevel()
	}

	logFile := automationconfig.DefaultAgentLogFile
	if mdb.GetAgentLogFile() != "" {
		logFile = mdb.GetAgentLogFile()
	}

	maxLogFileDurationHours := automationconfig.DefaultAgentMaxLogFileDurationHours
	if mdb.GetAgentMaxLogFileDurationHours() != 0 {
		maxLogFileDurationHours = mdb.GetAgentMaxLogFileDurationHours()
	}

	settings := map[string]string{
		"cluster":              clusterFilePath,
		"healthCheckFilePath":  agentHealthStatusFilePathValue,
		"serveStatusPort":      "5000",
		"skipMongoStart":       "true",
		"noDaemonize":          "true",
		"useLocalMongoDbTools": "true",
		"logLevel":             string(logLevel),
	}
	// Not setting logFile makes the agent log to stdout. Setting logFile to /dev/stdout makes the agent fail
	// opening /dev/stdout-verbose, so an unset logFile keeps DefaultAgentLogFile and only "/dev/stdout" logs to stdout.
	if logFile != "/dev/stdout" {
		settings["logFile"] = logFile
		settings["maxLogFileDurationHrs"] = strconv.Itoa(maxLogFileDurationHours)
	}

	var content strings.Builder
	for _, key := range slices.Sorted(maps.Keys(settings)) {
		content.WriteString(key + "=" + settings[key] + "\n")
	}
	return content.String()
}

// AutomationAgentCommand returns the full command array for the automation agent container.
func AutomationAgentCommand() []string {
	return []string{"/bin/bash", "-c", MongodbUserCommand + "agent/mongodb-agent -f " + path.Join(util.AgentSettingsPath, util.AgentSettingsFileName)}
}

func mongodbAgentContainer(automationConfigSecretName string, volumeMounts []corev1.VolumeMount, agentImage string) container.Modification {
	_, containerSecurityContext := podtemplatespec.WithDefaultSecurityContextsModifications()
	return container.Apply(
		container.WithName(AgentName),
		container.WithImage(agentImage),
		container.WithImagePullPolicy(corev1.PullAlways),
		container.WithReadinessProbe(DefaultReadiness()),
		container.WithResourceRequirements(resourcerequirements.Defaults()),
		container.WithVolumeMounts(volumeMounts),
		container.WithCommand(AutomationAgentCommand()),
		containerSecurityContext,
		container.WithEnvs(
			corev1.EnvVar{
				Name:  headlessAgentEnv,
				Value: "true",
			},
			corev1.EnvVar{
				Name: podNamespaceEnv,
				ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{
						APIVersion: "v1",
						FieldPath:  "metadata.namespace",
					},
				},
			},
			corev1.EnvVar{
				Name:  automationConfigEnv,
				Value: automationConfigSecretName,
			},
			corev1.EnvVar{
				Name:  agentHealthStatusFilePathEnv,
				Value: agentHealthStatusFilePathValue,
			},
		),
	)
}

func versionUpgradeHookInit(volumeMount []corev1.VolumeMount, versionUpgradeHookImage string) container.Modification {
	_, containerSecurityContext := podtemplatespec.WithDefaultSecurityContextsModifications()
	return container.Apply(
		container.WithName(versionUpgradeHookName),
		container.WithCommand([]string{"cp", "version-upgrade-hook", "/hooks/version-upgrade"}),
		container.WithImage(versionUpgradeHookImage),
		container.WithResourceRequirements(resourcerequirements.Defaults()),
		container.WithImagePullPolicy(corev1.PullAlways),
		container.WithVolumeMounts(volumeMount),
		containerSecurityContext,
	)
}

func DefaultReadiness() probes.Modification {
	return probes.Apply(
		probes.WithExecCommand([]string{readinessProbePath}),
		probes.WithFailureThreshold(40),
		probes.WithInitialDelaySeconds(5),
	)
}

// MongodStartupProbe holds off the liveness probe of the mongod container until mongod accepts
// connections. Before that the container waits for the configuration the agent writes, sleeps and may
// run the version upgrade hook, so the threshold is generous: ten minutes.
func MongodStartupProbe(port int) probes.Modification {
	return probes.Apply(
		probes.WithHandler(corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(int32(port))}}),
		probes.WithPeriodSeconds(10),
		probes.WithTimeoutSeconds(5),
		probes.WithFailureThreshold(60),
	)
}

// MongodLivenessProbe restarts the mongod container when mongod is still running but has stopped
// accepting connections, which a crash restart doesn't cover. The timings are conservative, five
// minutes, so that a busy member is never restarted.
func MongodLivenessProbe(port int) probes.Modification {
	return probes.Apply(
		probes.WithHandler(corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(int32(port))}}),
		probes.WithPeriodSeconds(30),
		probes.WithTimeoutSeconds(5),
		probes.WithFailureThreshold(10),
	)
}

func dataPvc(dataVolumeName string) persistentvolumeclaim.Modification {
	return persistentvolumeclaim.Apply(
		persistentvolumeclaim.WithName(dataVolumeName),
		persistentvolumeclaim.WithAccessModes(corev1.ReadWriteOnce),
		persistentvolumeclaim.WithResourceRequests(resourcerequirements.BuildDefaultStorageRequirements()),
	)
}

func logsPvc(logsVolumeName string) persistentvolumeclaim.Modification {
	return persistentvolumeclaim.Apply(
		persistentvolumeclaim.WithName(logsVolumeName),
		persistentvolumeclaim.WithAccessModes(corev1.ReadWriteOnce),
		persistentvolumeclaim.WithResourceRequests(resourcerequirements.BuildStorageRequirements("2G")),
	)
}

// readinessProbeInit returns a modification function which will add the readiness probe container.
// this container will copy the readiness probe binary into the /opt/scripts directory.
func readinessProbeInit(volumeMount []corev1.VolumeMount, readinessProbeImage string) container.Modification {
	_, containerSecurityContext := podtemplatespec.WithDefaultSecurityContextsModifications()
	return container.Apply(
		container.WithName(ReadinessProbeContainerName),
		container.WithCommand([]string{"cp", "/probes/readinessprobe", "/opt/scripts/readinessprobe"}),
		container.WithImage(readinessProbeImage),
		container.WithImagePullPolicy(corev1.PullAlways),
		container.WithVolumeMounts(volumeMount),
		container.WithResourceRequirements(resourcerequirements.Defaults()),
		containerSecurityContext,
	)
}

// buildSignalHandling returns the signal handling setup for static architecture
func buildSignalHandling() string {
	return fmt.Sprintf(`
# Signal handler for graceful shutdown in shared PID namespace
cleanup() {
	# Important! Keep this in sync with DefaultPodTerminationPeriodSeconds constant from constants.go
	termination_timeout_seconds=%d

	echo "MongoDB container received SIGTERM, shutting down gracefully..."

	if [ -n "$MONGOD_PID" ] && kill -0 "$MONGOD_PID" 2>/dev/null; then
		echo "Sending SIGTERM to mongod process $MONGOD_PID"
		kill -15 "$MONGOD_PID"

		echo "Waiting until mongod process is shutdown. Note, that if mongod process fails to shutdown in the time specified by the 'terminationGracePeriodSeconds' property (default ${termination_timeout_seconds} seconds) then the container will be killed by Kubernetes."

		# Use the same robust waiting mechanism as agent-launcher-lib.sh
		# We cannot use 'wait' for processes started in background, use spinning loop
		while [ -e "/proc/${MONGOD_PID}" ]; do
			sleep 0.1
		done

		echo "mongod process has exited"
	fi

	echo "MongoDB container shutdown complete"
	exit 0
}

# Set up signal handler for static architecture
trap cleanup SIGTERM
`, util.DefaultPodTerminationPeriodSeconds)
}

// buildMongodExecution returns the mongod execution command based on architecture
// in static we run /pause as pid1 and we need to ensure to redirect sigterm to the mongod process
func buildMongodExecution(filePath string, isStatic bool) string {
	if isStatic {
		return fmt.Sprintf(`mongod -f %s &
MONGOD_PID=$!
echo "Started mongod with PID $MONGOD_PID"

# Wait for mongod to finish
wait "$MONGOD_PID"`, filePath)
	}
	return fmt.Sprintf("exec mongod -f %s", filePath)
}

// buildMongodbCommand constructs the complete MongoDB container command
func buildMongodbCommand(filePath string, isStatic bool) string {
	signalHandling := ""
	if isStatic {
		signalHandling = buildSignalHandling()
	}

	mongodExec := buildMongodExecution(filePath, isStatic)

	return fmt.Sprintf(`%s
if [ -e "/hooks/version-upgrade" ]; then
	#run post-start hook to handle version changes (if exists)
    /hooks/version-upgrade
fi

# wait for config and keyfile to be created by the agent
echo "Waiting for config and keyfile files to be created by the agent..."
while ! [ -f %s -a -f %s ]; do
	sleep 3;
	echo "Waiting..."
done

# sleep is important after agent issues shutdown command
# k8s restarts the mongod container too quickly for the agent to realize mongod is down
echo "Sleeping for 15s..."
sleep 15

# start mongod with this configuration
echo "Starting mongod..."
%s
`, signalHandling, filePath, keyfileFilePath, mongodExec)
}

func mongodbContainer(mongodbImage string, volumeMounts []corev1.VolumeMount, additionalMongoDBConfig v1.MongodConfiguration, isStatic bool) container.Modification {
	filePath := additionalMongoDBConfig.GetDBDataDir() + "/" + automationMongodConfFileName
	mongoDbCommand := buildMongodbCommand(filePath, isStatic)

	containerCommand := []string{
		"/bin/sh",
		"-c",
		mongoDbCommand,
	}

	_, containerSecurityContext := podtemplatespec.WithDefaultSecurityContextsModifications()

	return container.Apply(
		container.WithName(MongodbName),
		container.WithImage(mongodbImage),
		container.WithResourceRequirements(resourcerequirements.Defaults()),
		container.WithCommand(containerCommand),
		// The official image provides both CMD and ENTRYPOINT. We're reusing the former and need to replace
		// the latter with an empty string.
		container.WithArgs([]string{""}),
		container.WithStartupProbe(MongodStartupProbe(additionalMongoDBConfig.GetDBPort())),
		container.WithLivenessProbe(MongodLivenessProbe(additionalMongoDBConfig.GetDBPort())),
		containerSecurityContext,
		container.WithEnvs(
			collectEnvVars()...,
		),
		container.WithVolumeMounts(volumeMounts),
	)
}

// Function to collect and return the environment variables to be used in the
// MongoDB container.
func collectEnvVars() []corev1.EnvVar {
	var envVars []corev1.EnvVar

	envVars = append(envVars, corev1.EnvVar{
		Name:  agentHealthStatusFilePathEnv,
		Value: "/healthstatus/agent-health-status.json",
	})

	addEnvVarIfSet := func(name string) {
		value := os.Getenv(name) // nolint:forbidigo
		if value != "" {
			envVars = append(envVars, corev1.EnvVar{
				Name:  name,
				Value: value,
			})
		}
	}

	addEnvVarIfSet(config.ReadinessProbeLoggerBackups)
	addEnvVarIfSet(config.ReadinessProbeLoggerMaxSize)
	addEnvVarIfSet(config.ReadinessProbeLoggerMaxAge)
	addEnvVarIfSet(config.ReadinessProbeLoggerCompress)
	addEnvVarIfSet(config.WithAgentFileLogging)

	return envVars
}
