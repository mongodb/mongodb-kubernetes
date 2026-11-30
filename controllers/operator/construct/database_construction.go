package construct

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"

	"go.uber.org/zap"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/certs"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/container"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/persistentvolumeclaim"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/podtemplatespec"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/probes"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/maputil"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/scale"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
)

const (
	// Volume constants
	PvcNameDatabaseScripts = "database-scripts"
	PvcMountPathScripts    = "/opt/scripts"

	caCertMountPath = "/mongodb-automation/certs"
	// CaCertName is the name of the volume with the CA Cert
	CaCertName = "ca-cert-volume"

	databaseLivenessProbeCommand  = "/opt/scripts/probe.sh"
	databaseReadinessProbeCommand = "/opt/scripts/readinessprobe"

	InitDatabaseContainerName = "mongodb-kubernetes-init-database"

	// Database environment variable names
	InitDatabaseVersionEnv = "INIT_DATABASE_VERSION"
	DatabaseVersionEnv     = "DATABASE_VERSION"

	// PodAntiAffinityLabelKey defines the anti affinity rule label. The main rule is to spread entities inside one statefulset
	// (aka replicaset) to different locations, so pods having the same label shouldn't coexist on the node that has
	// the same topology key
	PodAntiAffinityLabelKey = "pod-anti-affinity"

	// AGENT_API_KEY secret path
	AgentAPIKeySecretPath = "/mongodb-automation/agent-api-key" //nolint
	AgentAPIKeyVolumeName = "agent-api-key"                     //nolint

	AgentSettingsFileName = "automation-agent.conf"
	AgentSettingsVolume   = "agent-settings"
	AgentSettingsPath     = "/etc/mongodb-agent"
	AgentSettingsHash     = "mongodb.com/agent-startup-config-hash"

	// ManagedServerCABundleHashAnnotation is the database pod template annotation holding the
	// hash of the operator-managed server CA bundle the members trust.
	ManagedServerCABundleHashAnnotation = "managedServerCABundleHash"

	// ManagedClientCABundleHashAnnotation is the database pod template annotation holding the
	// hash of the operator-managed client CA bundle, set only when the members mount it.
	ManagedClientCABundleHashAnnotation = "managedClientCABundleHash"

	LogFileAutomationAgentEnv        = "MDB_LOG_FILE_AUTOMATION_AGENT"
	LogFileAutomationAgentVerboseEnv = "MDB_LOG_FILE_AUTOMATION_AGENT_VERBOSE"
	LogFileMongoDBAuditEnv           = "MDB_LOG_FILE_MONGODB_AUDIT"
	LogFileMongoDBEnv                = "MDB_LOG_FILE_MONGODB"
	LogFileAgentMonitoringEnv        = "MDB_LOG_FILE_MONITORING_AGENT"
	LogFileAgentBackupEnv            = "MDB_LOG_FILE_BACKUP_AGENT"
	DownloadBaseEnv                  = "MMS_DOWNLOAD_BASE"
	MmsHomeEnv                       = "MMS_HOME"
	MmsLogDirEnv                     = "MMS_LOG_DIR"
	StaticContainersArchitectureEnv  = "MDB_STATIC_CONTAINERS_ARCHITECTURE"
)

type StsType int

const (
	Undefined StsType = iota
	ReplicaSet
	Mongos
	Config
	Shard
	Standalone
	MultiReplicaSet
)

// DatabaseStatefulSetOptions contains all the different values that are variable between
// StatefulSets. Depending on which StatefulSet is being built, a number of these will be pre-set,
// while the remainder will be configurable via configuration functions which modify this type.
type DatabaseStatefulSetOptions struct {
	Replicas int
	Name     string

	// We use one common CA bundle ConfigMap per resource/deployment (<resource>-managed-{server,client}-ca-bundle).
	// DatabaseStatefulSetOptions.Name differs per sharded component (mongos, configserver, each shard)
	// because it's set to the STS name, so it can't be used to find that ConfigMap. OwnerResourceName
	// holds the owning resource name for the lookup of the CA bundle. Only the sharded components set it,
	// elsewhere (e.g. RS) it's empty and the volume builder falls back to DatabaseStatefulSetOptions.Name,
	// which already equals the resource name there.
	OwnerResourceName string

	ServiceName             string
	PodSpec                 *mdbv1.PodSpecWrapper
	PodVars                 *env.PodEnvVars
	CurrentAgentAuthMode    string
	CertificateHash         string
	AgentCertHash           string
	PrometheusTLSCertHash   string
	InternalClusterHash     string
	ServicePort             int32
	Persistent              *bool
	OwnerReference          []metav1.OwnerReference
	AgentConfig             *mdbv1.AgentConfig
	StatefulSetSpecOverride *appsv1.StatefulSetSpec
	StsType                 StsType
	AdditionalMongodConfig  *mdbv1.AdditionalMongodConfig

	// ExternalAccessConfiguration is the external access configuration in force for this
	// StatefulSet's tier and member cluster. Nil means this tier is not externally exposed.
	//
	// It differs from spec.externalAccess, which is only one of the places a tier's
	// configuration can come from. MongoDbSpec.EffectiveExternalAccessConfiguration picks
	// between them, preferring the per-member-cluster entry in the tier's clusterSpecList,
	// then the per-tier spec.<tier>.externalAccess, and falling back to the top-level
	// spec.externalAccess only for multi-cluster and for mongos. Callers set this field from
	// that function, and consumers read it rather than mdb.Spec.ExternalAccessConfiguration,
	// which would be wrong for a sharded cluster's config server and shards.
	ExternalAccessConfiguration *mdbv1.ExternalAccessConfiguration

	InitDatabaseImage      string
	DatabaseNonStaticImage string
	MongodbImage           string
	AgentImage             string
	CustomAgentURL         string

	// ManagedServerCABundleHash and ManagedClientCABundleHash are the hashes of the
	// operator-managed CA bundles the members mount. A running member keeps the TLS client state
	// it built with the bundle it loaded, so a widened or pruned bundle has to replace the pods.
	ManagedServerCABundleHash string
	ManagedClientCABundleHash string

	Annotations map[string]string
	VaultConfig vault.VaultConfiguration
	ExtraEnvs   []corev1.EnvVar
	Labels      map[string]string
	StsLabels   map[string]string

	// ExternalAgentVersion sets the agent version to download when spec.externalMembers is non-empty:
	// databaseEnvVars forwards it as MDB_AGENT_VERSION.
	ExternalAgentVersion string

	// AgentCertPath is the absolute path to the agent PEM (Ops Manager tls.autoPEMKeyFilePath). When set and not
	// equal to AgentCertMountPath/<AgentCertHash>, the StatefulSet uses an items-based secret mount at this path.
	AgentCertPath string

	// These fields are only relevant for multi-cluster
	MultiClusterMode bool // should always be "false" in single-cluster
	// This needs to be provided for the multi-cluster statefulsets as they contain a member index in the name.
	// The name override is used for naming the statefulset and the pod affinity label.
	// The certificate secrets and other dependencies named using the resource name will use the `Name` field.
	StatefulSetNameOverride       string // this needs to be overriden of the
	HostNameOverrideConfigmapName string

	AgentDebug          bool
	AgentDebugImage     string
	DefaultArchitecture architectures.DefaultArchitecture

	// MongodbProxyImage is the full reference of the internal mongodb-proxy image.
	MongodbProxyImage string
	// ImagePullPolicy is the pull policy the operator applies to every image it renders.
	ImagePullPolicy corev1.PullPolicy

	DownloadBase string

	// AgentCredentialHash covers the API key the agent reads at startup, so rotating the key rolls
	// the pods. The controller sets it with the WithAgentCredentialHash option.
	AgentCredentialHash string
	// VaultInjectsAgentAPIKey leaves out the Kubernetes key Secret volume because Vault injects the key.
	// The WithVaultInjectedAgentAPIKey option sets it, so the zero value keeps the volume.
	VaultInjectsAgentAPIKey bool
}

func WithDefaultArchitecture(defaultArchitecture architectures.DefaultArchitecture) func(options *DatabaseStatefulSetOptions) {
	return func(options *DatabaseStatefulSetOptions) {
		options.DefaultArchitecture = defaultArchitecture
	}
}

// AgentSettingsSource returns the agent config and StatefulSet override the options carry.
func (d DatabaseStatefulSetOptions) AgentSettingsSource() AgentSettingsSource {
	return AgentSettingsSource{Config: d.AgentConfig, Override: d.StatefulSetSpecOverride}
}

func (d DatabaseStatefulSetOptions) IsMongos() bool {
	return d.StsType == Mongos
}

func (d DatabaseStatefulSetOptions) GetStatefulSetName() string {
	if d.StatefulSetNameOverride != "" {
		return d.StatefulSetNameOverride
	}
	return d.Name
}

// GetDownloadBase returns the configured download base, falling back to util.DefaultPvcMmsMountPath
// when unset. Leaving DownloadBase empty in the struct therefore yields the same behavior as before
// the field was introduced.
func (d DatabaseStatefulSetOptions) GetDownloadBase() string {
	if d.DownloadBase != "" {
		return d.DownloadBase
	}
	return util.DefaultPvcMmsMountPath
}

// databaseStatefulSetSource is an interface which provides all the required fields to fully construct
// a database StatefulSet.
type databaseStatefulSetSource interface {
	GetName() string
	GetNamespace() string

	GetSecurity() *mdbv1.Security

	GetPrometheus() *v1.Prometheus

	GetAnnotations() map[string]string

	GetDownloadBase() string

	IsRoleAppDB() bool
}

// DatabaseAgentSettingsSource returns the agent settings source of a single-cluster database.
func DatabaseAgentSettingsSource(mdb mdbv1.MongoDB) AgentSettingsSource {
	source := AgentSettingsSource{Config: &mdb.Spec.Agent}
	if mdb.Spec.PodSpec.PodTemplateWrapper.PodTemplate != nil {
		source.Override = &appsv1.StatefulSetSpec{Template: *mdb.Spec.PodSpec.PodTemplateWrapper.PodTemplate}
	}
	return source
}

// ShardedAgentSettingsSource returns the agent settings source of a sharded cluster component in a member cluster.
func ShardedAgentSettingsSource(componentSpec *mdbv1.ShardedClusterComponentSpec, memberClusterName string) AgentSettingsSource {
	source := AgentSettingsSource{Config: componentSpec.GetAgentConfig()}
	if configuration := componentSpec.GetClusterSpecItem(memberClusterName).StatefulSetConfiguration; configuration != nil {
		source.Override = &configuration.SpecWrapper.Spec
	}
	return source
}

// StandaloneOptions returns a set of options which will configure a Standalone StatefulSet
func StandaloneOptions(additionalOpts ...func(options *DatabaseStatefulSetOptions)) func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
	return func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
		var stsSpec *appsv1.StatefulSetSpec = nil
		if mdb.Spec.PodSpec.PodTemplateWrapper.PodTemplate != nil {
			stsSpec = &appsv1.StatefulSetSpec{Template: *mdb.Spec.PodSpec.PodTemplateWrapper.PodTemplate}
		}

		opts := DatabaseStatefulSetOptions{
			Replicas:                1,
			Name:                    mdb.Name,
			ServiceName:             mdb.ServiceName(),
			PodSpec:                 NewDefaultPodSpecWrapper(*mdb.Spec.PodSpec),
			ServicePort:             mdb.Spec.AdditionalMongodConfig.GetPortOrDefault(),
			Persistent:              mdb.Spec.Persistent,
			OwnerReference:          kube.BaseOwnerReference(&mdb),
			AgentConfig:             &mdb.Spec.Agent,
			StatefulSetSpecOverride: stsSpec,
			MultiClusterMode:        mdb.Spec.IsMultiCluster(),
			StsType:                 Standalone,
			// create.DatabaseInKubernetes creates or deletes the per-pod external services based on
			// opts.ExternalAccessConfiguration, so leaving it unset would delete the external
			// service of a standalone that configures spec.externalAccess. A standalone has no
			// tiers, so the top-level field is the only source, as it is for a replica set.
			ExternalAccessConfiguration: mdb.Spec.ExternalAccessConfiguration,
			// Standalone deliberately leaves DownloadBase unset: it does not support configuring the
			// download base (used only for VM migration), so GetDownloadBase falls back to the default.
		}

		for _, opt := range additionalOpts {
			opt(&opts)
		}

		return opts
	}
}

// ReplicaSetOptions returns a set of options which will configure a ReplicaSet StatefulSet
func ReplicaSetOptions(additionalOpts ...func(options *DatabaseStatefulSetOptions)) func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
	return func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
		var stsSpec *appsv1.StatefulSetSpec = nil
		if mdb.Spec.PodSpec.PodTemplateWrapper.PodTemplate != nil {
			stsSpec = &appsv1.StatefulSetSpec{Template: *mdb.Spec.PodSpec.PodTemplateWrapper.PodTemplate}
		}

		opts := DatabaseStatefulSetOptions{
			Replicas:                    scale.ReplicasThisReconciliation(&mdb),
			Name:                        mdb.Name,
			ServiceName:                 mdb.ServiceName(),
			Annotations:                 map[string]string{"type": "Replicaset"},
			PodSpec:                     NewDefaultPodSpecWrapper(*mdb.Spec.PodSpec),
			ServicePort:                 mdb.Spec.AdditionalMongodConfig.GetPortOrDefault(),
			Persistent:                  mdb.Spec.Persistent,
			OwnerReference:              kube.BaseOwnerReference(&mdb),
			AgentConfig:                 &mdb.Spec.Agent,
			StatefulSetSpecOverride:     stsSpec,
			Labels:                      mdb.Labels,
			MultiClusterMode:            mdb.Spec.IsMultiCluster(),
			StsType:                     ReplicaSet,
			DownloadBase:                mdb.Spec.GetDownloadBase(),
			ExternalAccessConfiguration: mdb.Spec.ExternalAccessConfiguration,
		}

		if mdb.Spec.DbCommonSpec.GetExternalDomain() != nil {
			opts.HostNameOverrideConfigmapName = mdb.GetHostNameOverrideConfigmapName()
		}

		for _, opt := range additionalOpts {
			opt(&opts)
		}

		return opts
	}
}

// shardedOptions group the shared logic for creating Shard, Config servers, and mongos options
func shardedOptions(cfg shardedOptionCfg, additionalOpts ...func(options *DatabaseStatefulSetOptions)) DatabaseStatefulSetOptions {
	clusterComponentSpec := cfg.componentSpec.GetClusterSpecItem(cfg.memberClusterName)
	statefulSetConfiguration := clusterComponentSpec.StatefulSetConfiguration
	var statefulSetSpecOverride *appsv1.StatefulSetSpec
	if statefulSetConfiguration != nil {
		statefulSetSpecOverride = &statefulSetConfiguration.SpecWrapper.Spec
	}

	podSpec := mdbv1.MongoDbPodSpec{}
	if clusterComponentSpec.PodSpec != nil && clusterComponentSpec.PodSpec.Persistence != nil {
		// Here, we explicitly ignore any other fields than Persistence
		// Although we still support the PodTemplate field in the Sharded Cluster CRD, when preparing the
		// ShardedClusterComponentSpec with functions prepareDesired[...]Configuration in the sharded controller, we
		// store anything related to the pod template in the clusterSpecList.StatefulSetConfiguration fields
		// The ShardOverrides.ClusterSpecList.PodSpec shouldn't contain anything relevant for the PodTemplate
		podSpec = mdbv1.MongoDbPodSpec{Persistence: clusterComponentSpec.PodSpec.Persistence}
	}

	opts := DatabaseStatefulSetOptions{
		Name:                    cfg.rsName,
		OwnerResourceName:       cfg.mdb.Name,
		ServiceName:             cfg.serviceName,
		Annotations:             map[string]string{"type": "ShardedCluster"},
		PodSpec:                 NewDefaultPodSpecWrapper(podSpec),
		ServicePort:             cfg.componentSpec.GetAdditionalMongodConfig().GetPortOrDefault(),
		OwnerReference:          cfg.mdb.OwnerReferenceForMemberCluster(),
		AgentConfig:             cfg.componentSpec.GetAgentConfig(),
		StatefulSetSpecOverride: statefulSetSpecOverride,
		Labels:                  cfg.mdb.Labels,
		MultiClusterMode:        cfg.mdb.Spec.IsMultiCluster(),
		Persistent:              cfg.persistent,
		StsType:                 cfg.stsType,
		DownloadBase:            cfg.mdb.Spec.GetDownloadBase(),
	}

	opts.ExternalAccessConfiguration = cfg.mdb.Spec.EffectiveExternalAccessConfiguration(cfg.componentSpec, shardedClusterTierForStsType(cfg.stsType), cfg.memberClusterName)

	// Multi-cluster always needs the override because processes are addressed by per-pod service
	// FQDN rather than by pod name. Single-cluster needs it for any tier published under an external
	// domain, so the process self-identifies as its external hostname rather than its internal one.
	// This subsumes the mongos-only case that MongosOptions used to handle.
	externalDomain := cfg.mdb.Spec.EffectiveExternalDomain(cfg.componentSpec, shardedClusterTierForStsType(cfg.stsType), cfg.memberClusterName)
	if cfg.mdb.Spec.IsMultiCluster() || externalDomain != nil {
		opts.HostNameOverrideConfigmapName = cfg.mdb.GetHostNameOverrideConfigmapName()
	}
	for _, opt := range additionalOpts {
		opt(&opts)
	}

	return opts
}

type shardedOptionCfg struct {
	mdb               mdbv1.MongoDB
	componentSpec     *mdbv1.ShardedClusterComponentSpec
	rsName            string
	serviceName       string
	memberClusterName string
	stsType           StsType
	persistent        *bool
}

func shardedClusterTierForStsType(stsType StsType) mdbv1.ShardedClusterTier {
	switch stsType {
	case Config:
		return mdbv1.TierConfigSrv
	case Mongos:
		return mdbv1.TierMongos
	default:
		return mdbv1.TierShard
	}
}

// ShardOptions returns a set of options which will configure single Shard StatefulSet
func ShardOptions(shardNum int, shardSpec *mdbv1.ShardedClusterComponentSpec, memberClusterName string, additionalOpts ...func(options *DatabaseStatefulSetOptions)) func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
	return func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
		cfg := shardedOptionCfg{
			mdb:               mdb,
			componentSpec:     shardSpec,
			rsName:            mdb.ShardName(shardNum),
			memberClusterName: memberClusterName,
			serviceName:       mdb.ShardServiceName(),
			stsType:           Shard,
			persistent:        mdb.Spec.Persistent,
		}

		return shardedOptions(cfg, additionalOpts...)
	}
}

// ConfigServerOptions returns a set of options which will configure a Config Server StatefulSet
func ConfigServerOptions(configSrvSpec *mdbv1.ShardedClusterComponentSpec, memberClusterName string, additionalOpts ...func(options *DatabaseStatefulSetOptions)) func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
	return func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
		cfg := shardedOptionCfg{
			mdb:               mdb,
			componentSpec:     configSrvSpec,
			rsName:            mdb.ConfigRsName(),
			memberClusterName: memberClusterName,
			serviceName:       mdb.ConfigSrvServiceName(),
			stsType:           Config,
			persistent:        mdb.Spec.Persistent,
		}

		return shardedOptions(cfg, additionalOpts...)
	}
}

// MongosOptions returns a set of options which will configure a Mongos StatefulSet
func MongosOptions(mongosSpec *mdbv1.ShardedClusterComponentSpec, memberClusterName string, additionalOpts ...func(options *DatabaseStatefulSetOptions)) func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
	return func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions {
		cfg := shardedOptionCfg{
			mdb:               mdb,
			componentSpec:     mongosSpec,
			rsName:            mdb.MongosRsName(),
			memberClusterName: memberClusterName,
			serviceName:       mdb.ServiceName(),
			stsType:           Mongos,
			persistent:        new(false),
		}

		return shardedOptions(cfg, additionalOpts...)
	}
}

// ApplyManagedCABundleHashAnnotations puts the effective managed CA bundle hashes on the pod
// template. It runs after user StatefulSet/StatefulSetSpec overrides, so an override cannot remove
// the annotation and silently disable the rollout a widened or pruned bundle requires.
func ApplyManagedCABundleHashAnnotations(sts *appsv1.StatefulSet, serverHash, clientHash string) {
	annotations := map[string]string{}
	if serverHash != "" {
		annotations[ManagedServerCABundleHashAnnotation] = serverHash
	}
	if clientHash != "" {
		annotations[ManagedClientCABundleHashAnnotation] = clientHash
	} else if serverHash != "" {
		delete(sts.Spec.Template.Annotations, ManagedClientCABundleHashAnnotation)
	}
	if len(annotations) > 0 {
		podtemplatespec.WithAnnotations(annotations)(&sts.Spec.Template)
	}
}

func DatabaseStatefulSet(mdb mdbv1.MongoDB, stsOptFunc func(mdb mdbv1.MongoDB) DatabaseStatefulSetOptions, log *zap.SugaredLogger) appsv1.StatefulSet {
	return DatabaseStatefulSetFromOptions(mdb, stsOptFunc(mdb), log)
}

// DatabaseStatefulSetFromOptions builds the StatefulSet from options that are already final. Callers
// that read a Secret to fill the options in build them once and pass the value here.
func DatabaseStatefulSetFromOptions(mdb mdbv1.MongoDB, stsOptions DatabaseStatefulSetOptions, log *zap.SugaredLogger) appsv1.StatefulSet {
	return DatabaseStatefulSetHelper(&mdb, &stsOptions, log)
}

func DatabaseStatefulSetHelper(mdb databaseStatefulSetSource, stsOpts *DatabaseStatefulSetOptions, log *zap.SugaredLogger) appsv1.StatefulSet {
	allSources := getAllMongoDBVolumeSources(mdb, *stsOpts, log)

	var extraEnvs []corev1.EnvVar
	for _, source := range allSources {
		if source.ShouldBeAdded() {
			extraEnvs = append(extraEnvs, source.GetEnvs()...)
		}
	}

	extraEnvs = append(extraEnvs, ReadDatabaseProxyVarsFromEnv()...)
	stsOpts.ExtraEnvs = extraEnvs

	templateFunc := buildMongoDBPodTemplateSpec(*stsOpts, mdb)
	sts := statefulset.New(buildDatabaseStatefulSetConfigurationFunction(mdb, templateFunc, *stsOpts, log))

	if len(stsOpts.Annotations) > 0 {
		sts.Annotations = merge.StringToStringMap(sts.Annotations, stsOpts.Annotations)
	}

	if len(stsOpts.Labels) > 0 {
		sts.Labels = merge.StringToStringMap(sts.Labels, util.StripOwnerLabels(stsOpts.Labels))
	}

	if len(stsOpts.StsLabels) > 0 {
		sts.Labels = merge.StringToStringMap(sts.Labels, stsOpts.StsLabels)
	}

	if stsOpts.StatefulSetSpecOverride != nil {
		sts.Spec = merge.StatefulSetSpecs(sts.Spec, WithoutHolderContainer(*stsOpts.StatefulSetSpecOverride, log))
	}

	applyAgentSettings(&sts, *stsOpts)
	ApplyManagedCABundleHashAnnotations(&sts, stsOpts.ManagedServerCABundleHash, stsOpts.ManagedClientCABundleHash)
	return sts
}

// buildVaultDatabaseSecretsToInject fully constructs the DatabaseSecretsToInject required to
// convert to annotations to configure vault.
func buildVaultDatabaseSecretsToInject(mdb databaseStatefulSetSource, opts DatabaseStatefulSetOptions) vault.DatabaseSecretsToInject {
	secretsToInject := vault.DatabaseSecretsToInject{Config: opts.VaultConfig}

	if mdb.GetSecurity().ShouldUseX509(opts.CurrentAgentAuthMode) || mdb.GetSecurity().ShouldUseClientCertificates() {
		secretName := mdb.GetSecurity().AgentClientCertificateSecretName(mdb.GetName())
		secretName = fmt.Sprintf("%s%s", secretName, certs.OperatorGeneratedCertSuffix)
		secretsToInject.AgentCerts = secretName
		secretsToInject.AgentCertsHash = opts.AgentCertHash
	}

	if mdb.GetSecurity().GetInternalClusterAuthenticationMode() == util.X509 {
		secretName := mdb.GetSecurity().InternalClusterAuthSecretName(opts.Name)
		secretName = fmt.Sprintf("%s%s", secretName, certs.OperatorGeneratedCertSuffix)
		secretsToInject.InternalClusterAuth = secretName
		secretsToInject.InternalClusterHash = opts.InternalClusterHash
	}

	// Enable prometheus injection
	prom := mdb.GetPrometheus()
	if prom != nil && prom.TLSSecretRef.Name != "" {
		// Only need to inject Prometheus TLS cert on Vault. Already done for Secret backend.
		secretsToInject.Prometheus = fmt.Sprintf("%s%s", prom.TLSSecretRef.Name, certs.OperatorGeneratedCertSuffix)
		secretsToInject.PrometheusTLSCertHash = opts.PrometheusTLSCertHash
	}

	// add vault specific annotations
	secretsToInject.AgentApiKey = mdbv1.AgentAPIKeySecretName(opts.PodVars.ProjectID)
	if _, ok := opts.AgentSettingsSource().APIKeyOverride(); ok {
		secretsToInject.AgentApiKey = AgentAPIKeyOverrideSecretName(opts.GetStatefulSetName())
	}
	if mdb.GetSecurity().IsTLSEnabled() {
		secretName := mdb.GetSecurity().MemberCertificateSecretName(opts.Name)
		secretsToInject.MemberClusterAuth = fmt.Sprintf("%s%s", secretName, certs.OperatorGeneratedCertSuffix)
		secretsToInject.MemberClusterHash = opts.CertificateHash
	}
	return secretsToInject
}

// podAntiAffinityName returns the value identifying a resource's pods in the pod-anti-affinity
// label, from which the StatefulSet selector is built. A role-AppDB resource adopts the Ops
// Manager AppDB StatefulSet, whose selector carries the per-cluster StatefulSet name, so it must
// produce the same value; every other resource keeps the resource name so existing StatefulSets
// stay updatable on upgrade (spec.selector is immutable).
func podAntiAffinityName(mdb databaseStatefulSetSource, opts DatabaseStatefulSetOptions) string {
	if mdb.IsRoleAppDB() {
		return opts.GetStatefulSetName()
	}
	return opts.Name
}

// buildDatabaseStatefulSetConfigurationFunction returns the function that will modify the StatefulSet
func buildDatabaseStatefulSetConfigurationFunction(mdb databaseStatefulSetSource, podTemplateSpecFunc podtemplatespec.Modification, opts DatabaseStatefulSetOptions, log *zap.SugaredLogger) statefulset.Modification {
	stsName := opts.GetStatefulSetName()

	podLabels := map[string]string{
		appLabelKey:             opts.ServiceName,
		util.OperatorLabelName:  util.OperatorLabelValue,
		PodAntiAffinityLabelKey: podAntiAffinityName(mdb, opts),
	}

	configurePodSpecSecurityContext, configureContainerSecurityContext := podtemplatespec.WithDefaultSecurityContextsModifications()

	configureImagePullSecrets := podtemplatespec.NOOP()
	name, found := env.Read(util.ImagePullSecrets) // nolint:forbidigo
	if found {
		configureImagePullSecrets = podtemplatespec.WithImagePullSecrets(name)
	}

	secretsToInject := buildVaultDatabaseSecretsToInject(mdb, opts)
	volumes, volumeMounts := getVolumesAndVolumeMounts(mdb, opts, secretsToInject.AgentCerts, secretsToInject.InternalClusterAuth)

	allSources := getAllMongoDBVolumeSources(mdb, opts, log)
	for _, source := range allSources {
		if source.ShouldBeAdded() {
			volumes = append(volumes, source.GetVolumes()...)
			volumeMounts = append(volumeMounts, source.GetVolumeMounts()...)
		}
	}

	var mounts []corev1.VolumeMount
	var pvcFuncs map[string]persistentvolumeclaim.Modification
	if opts.Persistent == nil || *opts.Persistent {
		pvcFuncs, mounts = buildPersistentVolumeClaimsFuncs(opts)
		volumeMounts = append(volumeMounts, mounts...)
	} else {
		volumes, volumeMounts = GetNonPersistentMongoDBVolumeMounts(volumes, volumeMounts)
	}

	volumesFunc := func(spec *corev1.PodTemplateSpec) {
		for _, v := range volumes {
			podtemplatespec.WithVolume(v)(spec)
		}
	}

	keys := make([]string, 0, len(pvcFuncs))
	for k := range pvcFuncs {
		keys = append(keys, k)
	}

	// ensure consistent order of PVCs
	sort.Strings(keys)

	volumeClaimFuncs := func(sts *appsv1.StatefulSet) {
		for _, name := range keys {
			statefulset.WithVolumeClaim(name, pvcFuncs[name])(sts)
		}
	}

	ssLabels := map[string]string{
		appLabelKey: opts.ServiceName,
	}

	podTemplateAnnotationFunc := podtemplatespec.NOOP()

	if vault.IsVaultSecretBackend() {
		podTemplateAnnotationFunc = podtemplatespec.Apply(podTemplateAnnotationFunc, podtemplatespec.WithAnnotations(secretsToInject.DatabaseAnnotations(mdb.GetNamespace())))
	}

	shareProcessNs := statefulset.NOOP()

	architecture := architectures.GetArchitecture(mdb.GetAnnotations(), opts.DefaultArchitecture)
	if architecture == architectures.Static {
		shareProcessNs = func(sts *appsv1.StatefulSet) {
			sts.Spec.Template.Spec.ShareProcessNamespace = new(true)
		}
	}

	var databaseImage string
	var staticMods []podtemplatespec.Modification
	if architecture != architectures.NonStatic {
		// Add volume mounts to all containers in static architecture
		// This runs after all containers have been added to the spec
		staticMods = append(staticMods, func(spec *corev1.PodTemplateSpec) {
			for i := range spec.Spec.Containers {
				container.WithVolumeMounts(volumeMounts)(&spec.Spec.Containers[i])
			}
		})
		databaseImage = opts.AgentImage
	} else {
		databaseImage = opts.DatabaseNonStaticImage
	}

	agentDebugMod := podtemplatespec.NOOP()
	if opts.AgentDebug {
		if opts.AgentDebugImage == "" {
			log.Warnf("%s is true but delve image is not configured. Plese configure %s", util.EnvVarDebug, util.EnvVarDebugImage)
		} else {
			shareProcessNs = func(sts *appsv1.StatefulSet) {
				sts.Spec.Template.Spec.ShareProcessNamespace = new(true)
			}

			agentDebugMod = podtemplatespec.WithInitContainer("delve-sidecar", func(c *corev1.Container) {
				container.WithImage(opts.AgentDebugImage)(c)
				container.WithRestartPolicy(corev1.ContainerRestartPolicyAlways)(c)
				container.WithPorts([]corev1.ContainerPort{
					{
						Name:          "delve",
						ContainerPort: 2345,
					},
				})(c)
			})
		}
	}

	podTemplateModifications := []podtemplatespec.Modification{
		podTemplateAnnotationFunc,
		podtemplatespec.WithAffinity(podAntiAffinityName(mdb, opts), PodAntiAffinityLabelKey, 100),
		podtemplatespec.WithTerminationGracePeriodSeconds(util.DefaultPodTerminationPeriodSeconds),
		podtemplatespec.WithPodLabels(podLabels),
		podtemplatespec.WithContainerByIndex(0, sharedDatabaseContainerFunc(databaseImage, *opts.PodSpec, volumeMounts, configureContainerSecurityContext, opts.ServicePort)),
		volumesFunc,
		configurePodSpecSecurityContext,
		configureImagePullSecrets,
		podTemplateSpecFunc,
		agentDebugMod,
	}
	podTemplateModifications = append(podTemplateModifications, staticMods...)

	return statefulset.Apply(
		// StatefulSet metadata
		statefulset.WithLabels(ssLabels),
		statefulset.WithName(stsName),
		statefulset.WithNamespace(mdb.GetNamespace()),
		// StatefulSet spec
		statefulset.WithMatchLabels(podLabels),
		statefulset.WithServiceName(opts.ServiceName),
		statefulset.WithReplicas(opts.Replicas),
		statefulset.WithOwnerReference(opts.OwnerReference),
		volumeClaimFuncs,
		shareProcessNs,
		statefulset.WithPodSpecTemplate(podtemplatespec.Apply(podTemplateModifications...)),
	)
}

func buildPersistentVolumeClaimsFuncs(opts DatabaseStatefulSetOptions) (map[string]persistentvolumeclaim.Modification, []corev1.VolumeMount) {
	var claims map[string]persistentvolumeclaim.Modification
	var mounts []corev1.VolumeMount

	podSpec := opts.PodSpec
	// if persistence not set or if single one is set
	if podSpec.Persistence == nil ||
		(podSpec.Persistence.SingleConfig == nil && podSpec.Persistence.MultipleConfig == nil) ||
		podSpec.Persistence.SingleConfig != nil {
		var config *v1.PersistenceConfig
		if podSpec.Persistence != nil && podSpec.Persistence.SingleConfig != nil {
			config = podSpec.Persistence.SingleConfig
		}
		// Single claim, multiple mounts using this claim. Note, that we use "subpaths" in the volume to mount to different
		// physical folders
		claims, mounts = createClaimsAndMountsSingleModeFunc(config, opts)
	} else if podSpec.Persistence.MultipleConfig != nil {
		defaultConfig := *podSpec.Default.Persistence.MultipleConfig

		// Multiple claims, multiple mounts. No subpaths are used and everything is mounted to the root of directory
		claims, mounts = createClaimsAndMountsMultiModeFunc(opts.PodSpec.Persistence, defaultConfig, opts.Labels)
	}
	return claims, mounts
}

func sharedDatabaseContainerFunc(databaseImage string, podSpecWrapper mdbv1.PodSpecWrapper, volumeMounts []corev1.VolumeMount, configureContainerSecurityContext container.Modification, port int32) container.Modification {
	return container.Apply(
		container.WithResourceRequirements(buildRequirementsFromPodSpec(podSpecWrapper)),
		container.WithPorts([]corev1.ContainerPort{{ContainerPort: port}}),
		container.WithImagePullPolicy(corev1.PullPolicy(env.ReadOrPanic(util.ImagePullPolicyEnv))), // nolint:forbidigo
		container.WithVolumeMounts(volumeMounts),
		container.WithImage(databaseImage),
		container.WithLivenessProbe(DatabaseLivenessProbe()),
		container.WithReadinessProbe(DatabaseReadinessProbe()),
		container.WithStartupProbe(DatabaseStartupProbe()),
		configureContainerSecurityContext,
	)
}

// getTLSPrometheusVolumeAndVolumeMount mounts Prometheus TLS Volumes from Secrets.
//
// These volumes will only be mounted when TLS has been enabled. They will
// contain the concatenated (PEM-format) certificates; which have been created
// by the Operator prior to this.
//
// Important: This function will not return Secret mounts in case of Vault backend!
//
// The Prometheus TLS Secret name is configured in:
//
// `spec.prometheus.tlsSecretRef.Name`
//
// The Secret will be mounted in:
// `/var/lib/mongodb-automation/secrets/prometheus`.
func getTLSPrometheusVolumeAndVolumeMount(prom *v1.Prometheus) ([]corev1.Volume, []corev1.VolumeMount) {
	volumes := []corev1.Volume{}
	volumeMounts := []corev1.VolumeMount{}

	if prom == nil || vault.IsVaultSecretBackend() {
		return volumes, volumeMounts
	}

	secretFunc := func(v *corev1.Volume) { v.Secret.Optional = new(true) }
	// Name of the Secret (PEM-format) with the concatenation of the certificate and key.
	secretName := prom.TLSSecretRef.Name + certs.OperatorGeneratedCertSuffix

	secretVolume := statefulset.CreateVolumeFromSecret(util.PrometheusSecretVolumeName, secretName, secretFunc)
	volumeMounts = append(volumeMounts, corev1.VolumeMount{
		MountPath: util.SecretVolumeMountPathPrometheus,
		Name:      secretVolume.Name,
	})
	volumes = append(volumes, secretVolume)

	return volumes, volumeMounts
}

// getAllMongoDBVolumeSources returns a slice of  MongoDBVolumeSource. These are used to determine which volumes
// and volume mounts should be added to the StatefulSet.
func getAllMongoDBVolumeSources(mdb databaseStatefulSetSource, databaseOpts DatabaseStatefulSetOptions, log *zap.SugaredLogger) []MongoDBVolumeSource {
	caVolume := &caVolumeSource{
		opts:   databaseOpts,
		logger: log,
	}
	tlsVolume := &tlsVolumeSource{
		security:     mdb.GetSecurity(),
		databaseOpts: databaseOpts,
		logger:       log,
	}

	var allVolumeSources []MongoDBVolumeSource
	allVolumeSources = append(allVolumeSources, caVolume)
	allVolumeSources = append(allVolumeSources, tlsVolume)

	return allVolumeSources
}

// getVolumesAndVolumeMounts returns all volumes and mounts required for the StatefulSet.
func getVolumesAndVolumeMounts(mdb databaseStatefulSetSource, databaseOpts DatabaseStatefulSetOptions, agentCertsSecretName, internalClusterAuthSecretName string) ([]corev1.Volume, []corev1.VolumeMount) {
	var volumesToAdd []corev1.Volume
	var volumeMounts []corev1.VolumeMount

	prometheusVolumes, prometheusVolumeMounts := getTLSPrometheusVolumeAndVolumeMount(mdb.GetPrometheus())

	volumesToAdd = append(volumesToAdd, prometheusVolumes...)
	volumeMounts = append(volumeMounts, prometheusVolumeMounts...)

	if !vault.IsVaultSecretBackend() && mdb.GetSecurity().ShouldUseX509(databaseOpts.CurrentAgentAuthMode) || mdb.GetSecurity().ShouldUseClientCertificates() {
		defaultAgentCertPath := filepath.Join(util.AgentCertMountPath, databaseOpts.AgentCertHash)
		if databaseOpts.AgentCertPath != "" && databaseOpts.AgentCertPath != defaultAgentCertPath {
			// Custom PEM path (e.g. spec.agents.autoPEMKeyFilePath): items mount (key=AgentCertHash, path=basename).
			certFileName := filepath.Base(databaseOpts.AgentCertPath)
			certDir := filepath.Dir(databaseOpts.AgentCertPath)
			agentSecretVolume := statefulset.CreateVolumeFromSecret(util.AgentSecretName, agentCertsSecretName, func(v *corev1.Volume) {
				v.Secret.Items = []corev1.KeyToPath{
					{Key: databaseOpts.AgentCertHash, Path: certFileName},
				}
			})
			volumeMounts = append(volumeMounts, corev1.VolumeMount{
				MountPath: certDir,
				Name:      agentSecretVolume.Name,
				ReadOnly:  true,
			})
			volumesToAdd = append(volumesToAdd, agentSecretVolume)
		} else {
			// Normal mode: mount the whole secret as a directory at AgentCertMountPath.
			// All hash-keyed cert files are accessible; hash changes trigger StatefulSet rollout.
			agentSecretVolume := statefulset.CreateVolumeFromSecret(util.AgentSecretName, agentCertsSecretName)
			volumeMounts = append(volumeMounts, corev1.VolumeMount{
				MountPath: util.AgentCertMountPath,
				Name:      agentSecretVolume.Name,
				ReadOnly:  true,
			})
			volumesToAdd = append(volumesToAdd, agentSecretVolume)
		}
	}

	// add volume for x509 cert used in internal cluster authentication
	if !vault.IsVaultSecretBackend() && mdb.GetSecurity().GetInternalClusterAuthenticationMode() == util.X509 {
		internalClusterAuthVolume := statefulset.CreateVolumeFromSecret(util.ClusterFileName, internalClusterAuthSecretName)
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			MountPath: util.InternalClusterAuthMountPath,
			Name:      internalClusterAuthVolume.Name,
			ReadOnly:  true,
		})
		volumesToAdd = append(volumesToAdd, internalClusterAuthVolume)
	}

	if !databaseOpts.VaultInjectsAgentAPIKey && databaseOpts.PodVars != nil {
		volumesToAdd = append(volumesToAdd, statefulset.CreateVolumeFromSecret(AgentAPIKeyVolumeName, mdbv1.AgentAPIKeySecretName(databaseOpts.PodVars.ProjectID)))
		volumeMounts = append(volumeMounts, statefulset.CreateVolumeMount(AgentAPIKeyVolumeName, AgentAPIKeySecretPath))
	}

	volumesToAdd, volumeMounts = GetNonPersistentAgentVolumeMounts(volumesToAdd, volumeMounts, databaseOpts.GetDownloadBase())

	return volumesToAdd, volumeMounts
}

// ValidateStaticGADatabaseKeyfileSameUser rejects a static-ga database pod whose Agent and database containers are
// explicitly set to different users. The launcher creates the keyfile with mode 0600, and mongod reads it.
func ValidateStaticGADatabaseKeyfileSameUser(annotations map[string]string, defaultArchitecture architectures.DefaultArchitecture, podSpec *mdbv1.PodSpecWrapper) error {
	var template *corev1.PodTemplateSpec
	if podSpec != nil {
		template = podSpec.PodTemplateWrapper.PodTemplate
	}
	return validateStaticGAKeyfileSameUser(annotations, defaultArchitecture, template, util.DatabaseContainerName)
}

// ValidateStaticGAAppDBKeyfileSameUser is the AppDB counterpart of ValidateStaticGADatabaseKeyfileSameUser.
func ValidateStaticGAAppDBKeyfileSameUser(annotations map[string]string, defaultArchitecture architectures.DefaultArchitecture, podSpec *mdbv1.MongoDbPodSpec) error {
	var template *corev1.PodTemplateSpec
	if podSpec != nil {
		template = podSpec.PodTemplateWrapper.PodTemplate
	}
	return validateStaticGAKeyfileSameUser(annotations, defaultArchitecture, template, util.MongodbContainerName)
}

// validateStaticGAKeyfileSameUser rejects a static-ga pod whose Agent and database containers are explicitly set to
// different users. The launcher creates the keyfile with mode 0600, and the Agent rewrites it atomically with the same
// mode. mongod in the database container reads it, so both containers must run as the same user when internal
// authentication uses a keyfile.
func validateStaticGAKeyfileSameUser(annotations map[string]string, defaultArchitecture architectures.DefaultArchitecture, template *corev1.PodTemplateSpec, databaseContainer string) error {
	if architectures.GetArchitecture(annotations, defaultArchitecture) != architectures.StaticGA || template == nil {
		return nil
	}
	agentUID, agentSet := effectiveRunAsUser(template.Spec, util.AgentContainerName)
	databaseUID, databaseSet := effectiveRunAsUser(template.Spec, databaseContainer)
	if agentSet && databaseSet && agentUID != databaseUID {
		return fmt.Errorf("static-ga requires the %s and %s containers to run as the same user, because the keyfile is mode 0600 and mongod reads it; they are set to %d and %d. Set the same securityContext.runAsUser on both containers, or remove the per-container override", util.AgentContainerName, databaseContainer, agentUID, databaseUID)
	}
	return nil
}

// effectiveRunAsUser returns the user a container runs as when the pod template sets it explicitly. A container
// value wins over the pod-level value. The image default is unknown, so the second result is false when neither
// the container nor the pod sets one.
func effectiveRunAsUser(spec corev1.PodSpec, containerName string) (int64, bool) {
	for _, c := range spec.Containers {
		if c.Name == containerName && c.SecurityContext != nil && c.SecurityContext.RunAsUser != nil {
			return *c.SecurityContext.RunAsUser, true
		}
	}
	if spec.SecurityContext != nil && spec.SecurityContext.RunAsUser != nil {
		return *spec.SecurityContext.RunAsUser, true
	}
	return 0, false
}

// buildMongoDBPodTemplateSpec constructs the podTemplateSpec for the MongoDB resource
func buildMongoDBPodTemplateSpec(opts DatabaseStatefulSetOptions, mdb databaseStatefulSetSource) podtemplatespec.Modification {
	var modifications podtemplatespec.Modification
	architecture := architectures.GetArchitecture(mdb.GetAnnotations(), opts.DefaultArchitecture)
	switch architecture {
	case architectures.NonStatic:
		modifications = buildNonStaticArchitecturePodTemplateSpec(opts, mdb)
	case architectures.StaticGA:
		modifications = buildStaticArchitecturePodTemplateSpec(opts, mdb, true)
	default:
		modifications = buildStaticArchitecturePodTemplateSpec(opts, mdb, false)
	}
	sharedModifications := sharedDatabaseConfiguration(opts, mdb)
	return podtemplatespec.Apply(sharedModifications, modifications)
}

// buildStaticArchitecturePodTemplateSpec constructs the podTemplateSpec for a static architecture.
func buildStaticArchitecturePodTemplateSpec(opts DatabaseStatefulSetOptions, mdb databaseStatefulSetSource, usesProxy bool) podtemplatespec.Modification {
	// /opt/scripts stays as the parent of the hostname override mount in /opt/scripts/config.
	// Static-ga mounts its own init-database image below and runs the launcher from it.
	var volumes []corev1.Volume
	var volumeMounts []corev1.VolumeMount
	// Both static modes run the launcher and the probes from the init-database image.
	volumes = append(volumes, initDatabaseImageVolume(opts.InitDatabaseImage, opts.ImagePullPolicy))
	if !usesProxy {
		volumes = append(volumes, statefulset.CreateVolumeFromEmptyDir("database-scripts"))
		volumeMounts = append(volumeMounts, databaseScriptsVolumeMount(false), initDatabaseImageVolumeMount())
	}

	_, configureContainerSecurityContext := podtemplatespec.WithDefaultSecurityContextsModifications()

	agentContainerModifications := []func(*corev1.Container){container.Apply(
		container.WithName(util.AgentContainerName),
		container.WithImage(opts.AgentImage),
		container.WithEnvs(databaseEnvVars(opts)...),
		container.WithArgs([]string{}),
		container.WithImagePullPolicy(corev1.PullPolicy(env.ReadOrPanic(util.ImagePullPolicyEnv))), // nolint:forbidigo
		container.WithLivenessProbe(probes.Apply(DatabaseLivenessProbe(), probes.WithExecCommand([]string{staticDatabaseLivenessProbeCmd}))),
		container.WithReadinessProbe(probes.Apply(DatabaseReadinessProbe(), probes.WithExecCommand([]string{staticDatabaseReadinessProbeCmd}))),
		container.WithStartupProbe(probes.Apply(DatabaseStartupProbe(), probes.WithExecCommand([]string{staticDatabaseLivenessProbeCmd}))),
		container.WithEnvs(logConfigurationToEnvVars(opts.AgentConfig.StartupParameters, opts.AdditionalMongodConfig)...),
		container.WithEnvs(staticContainersEnvVars(usesProxy)...),
		container.WithEnvs(readinessEnvironmentVariablesToEnvVars(opts.AgentConfig.ReadinessProbe.EnvironmentVariables)...),
		// Skip the agent image's shim, which waits for the holder container that no longer exists.
		container.WithCommand(staticAgentLauncherCommand(usesProxy)),
		container.WithVolumeMounts(volumeMounts),
		configureContainerSecurityContext,
	)}

	mongodContainerModifications := []func(*corev1.Container){container.Apply(
		container.WithName(util.DatabaseContainerName),
		container.WithResourceRequirements(buildRequirementsFromPodSpec(*opts.PodSpec)),
		container.WithImage(opts.MongodbImage),
		container.WithEnvs(databaseEnvVars(opts)...),
		container.WithEnvs(logConfigurationToEnvVars(opts.AgentConfig.StartupParameters, opts.AdditionalMongodConfig)...),
		container.WithCommand([]string{"bash", "-c", "tail -F -n0 ${MDB_LOG_FILE_MONGODB} mongodb_marker"}),
		configureContainerSecurityContext,
	)}

	if usesProxy {
		volumes = append(volumes,
			imageVolume(mongodbProxyVolumeName, opts.MongodbProxyImage, opts.ImagePullPolicy),
			mongodbProxySocketVolume(),
		)
		agentContainerModifications = append(agentContainerModifications,
			container.WithVolumeMounts([]corev1.VolumeMount{
				initDatabaseImageVolumeMount(),
				mongodbProxySocketMount(),
			}),
			container.WithLivenessProbe(staticGAAgentLivenessProbe()),
			container.WithStartupProbe(staticGAAgentStartupProbe()),
			container.WithReadinessProbe(staticGAAgentReadinessProbe()),
		)
		// The proxy replaces the marker command: it starts mongod/mongos only when the agent asks for it.
		mongodContainerModifications = append(mongodContainerModifications,
			container.WithCommand([]string{mongodbProxyBinaryPath}),
			container.WithArgs([]string{"-listen", MongodbProxyAddress}),
			container.WithVolumeMounts([]corev1.VolumeMount{
				readOnlyMount(mongodbProxyVolumeName, mongodbProxyMountPath),
				mongodbProxySocketMount(),
			}),
		)
	}

	if opts.HostNameOverrideConfigmapName != "" {
		volumes = append(volumes, statefulset.CreateVolumeFromConfigMap(opts.HostNameOverrideConfigmapName, opts.HostNameOverrideConfigmapName))
		hostnameOverrideModification := container.WithVolumeMounts([]corev1.VolumeMount{
			{
				Name:      opts.HostNameOverrideConfigmapName,
				MountPath: "/opt/scripts/config",
			},
		})
		agentContainerModifications = append(agentContainerModifications, hostnameOverrideModification)
		mongodContainerModifications = append(mongodContainerModifications, hostnameOverrideModification)
	}

	mods := []podtemplatespec.Modification{
		podtemplatespec.WithServiceAccount(util.MongoDBServiceAccount),
		podtemplatespec.WithServiceAccount(getServiceAccountName(opts)),
		podtemplatespec.WithVolumes(volumes),
		podtemplatespec.WithContainerByIndex(0, agentContainerModifications...),
		podtemplatespec.WithContainerByIndex(1, mongodContainerModifications...),
	}

	return podtemplatespec.Apply(mods...)
}

// buildNonStaticArchitecturePodTemplateSpec constructs the podTemplateSpec for non-static architecture
func buildNonStaticArchitecturePodTemplateSpec(opts DatabaseStatefulSetOptions, mdb databaseStatefulSetSource) podtemplatespec.Modification {
	// scripts volume is shared by the init container and the AppDB, so the startup
	// script can be copied over
	scriptsVolume := statefulset.CreateVolumeFromEmptyDir("database-scripts")
	scriptsMount := databaseScriptsVolumeMount(true)

	volumes := []corev1.Volume{scriptsVolume}
	volumeMounts := []corev1.VolumeMount{scriptsMount}

	initContainerModifications := []func(*corev1.Container){buildDatabaseInitContainer(opts.InitDatabaseImage, []corev1.VolumeMount{databaseScriptsVolumeMount(false)})}

	databaseContainerModifications := []func(*corev1.Container){container.Apply(
		container.WithName(util.DatabaseContainerName),
		container.WithImage(opts.DatabaseNonStaticImage),
		container.WithEnvs(databaseEnvVars(opts)...),
		container.WithCommand([]string{"/opt/scripts/agent-launcher.sh"}),
		container.WithVolumeMounts(volumeMounts),
		container.WithImagePullPolicy(corev1.PullPolicy(env.ReadOrPanic(util.ImagePullPolicyEnv))), // nolint:forbidigo
		container.WithLivenessProbe(DatabaseLivenessProbe()),
		container.WithEnvs(logConfigurationToEnvVars(opts.AgentConfig.StartupParameters, opts.AdditionalMongodConfig)...),
		container.WithEnvs(readinessEnvironmentVariablesToEnvVars(opts.AgentConfig.ReadinessProbe.EnvironmentVariables)...),
	)}

	if opts.HostNameOverrideConfigmapName != "" {
		volumes = append(volumes, statefulset.CreateVolumeFromConfigMap(opts.HostNameOverrideConfigmapName, opts.HostNameOverrideConfigmapName))
		hostnameOverrideModification := container.WithVolumeMounts([]corev1.VolumeMount{
			{
				Name:      opts.HostNameOverrideConfigmapName,
				MountPath: "/opt/scripts/config",
			},
		})
		initContainerModifications = append(initContainerModifications, hostnameOverrideModification)
		databaseContainerModifications = append(databaseContainerModifications, hostnameOverrideModification)
	}

	mods := []podtemplatespec.Modification{
		sharedDatabaseConfiguration(opts, mdb),
		podtemplatespec.WithServiceAccount(util.MongoDBServiceAccount),
		podtemplatespec.WithServiceAccount(getServiceAccountName(opts)),
		podtemplatespec.WithVolumes(volumes),
		podtemplatespec.WithContainerByIndex(0, databaseContainerModifications...),
		podtemplatespec.WithInitContainerByIndex(0, initContainerModifications...),
	}

	return podtemplatespec.Apply(mods...)
}

// getServiceAccountName returns the serviceAccount to be used by the mongoDB pod,
// it uses the "serviceAccountName" specified in the podSpec of CR, if it's not specified returns
// the default serviceAccount name
func getServiceAccountName(opts DatabaseStatefulSetOptions) string {
	podSpec := opts.PodSpec

	if podSpec != nil && podSpec.PodTemplateWrapper.PodTemplate != nil {
		if podSpec.PodTemplateWrapper.PodTemplate.Spec.ServiceAccountName != "" {
			return podSpec.PodTemplateWrapper.PodTemplate.Spec.ServiceAccountName
		}
	}

	return util.MongoDBServiceAccount
}

// sharedDatabaseConfiguration is a function which applies all the shared configuration
// between the appDb and MongoDB resources
func sharedDatabaseConfiguration(opts DatabaseStatefulSetOptions, mdb databaseStatefulSetSource) podtemplatespec.Modification {
	antiAffinityValue := podAntiAffinityName(mdb, opts)
	configurePodSpecSecurityContext, _ := podtemplatespec.WithDefaultSecurityContextsModifications()

	pullSecretsConfigurationFunc := podtemplatespec.NOOP()
	if pullSecrets, ok := env.Read(util.ImagePullSecrets); ok { // nolint:forbidigo
		pullSecretsConfigurationFunc = podtemplatespec.WithImagePullSecrets(pullSecrets)
	}

	return podtemplatespec.Apply(
		podtemplatespec.WithPodLabels(defaultPodLabels(opts.ServiceName, antiAffinityValue)),
		podtemplatespec.WithTerminationGracePeriodSeconds(util.DefaultPodTerminationPeriodSeconds),
		pullSecretsConfigurationFunc,
		configurePodSpecSecurityContext,
		podtemplatespec.WithAffinity(antiAffinityValue, PodAntiAffinityLabelKey, 100),
		podtemplatespec.WithTopologyKey(opts.PodSpec.GetTopologyKeyOrDefault(), 0),
	)
}

// readinessEnvironmentVariablesToEnvVars returns the environment variables to bet set in the readinessProbe container
func readinessEnvironmentVariablesToEnvVars(parameters mdbv1.EnvironmentVariables) []corev1.EnvVar {
	var finalParameters []corev1.EnvVar
	for key, value := range parameters {
		finalParameters = append(finalParameters, corev1.EnvVar{
			Name:  key,
			Value: value,
		})
	}
	sort.SliceStable(finalParameters, func(i, j int) bool {
		return finalParameters[i].Name > finalParameters[j].Name
	})

	return finalParameters
}

// AgentContainer returns the container that hosts the automation agent, or nil.
func AgentContainer(sts appsv1.StatefulSet) *corev1.Container {
	if agent := container.GetByName(util.AgentContainerName, sts.Spec.Template.Spec.Containers); agent != nil {
		return agent
	}
	return container.GetByName(util.DatabaseContainerName, sts.Spec.Template.Spec.Containers)
}

func logConfigurationToEnvVars(parameters mdbv1.StartupParameters, additionalMongodConfig *mdbv1.AdditionalMongodConfig) []corev1.EnvVar {
	var envVars []corev1.EnvVar
	envVars = append(envVars, getAutomationLogEnvVars(parameters)...)
	envVars = append(envVars, getAuditLogEnvVar(additionalMongodConfig))

	// the following are hardcoded log files where we don't support changing the names
	envVars = append(envVars, corev1.EnvVar{Name: LogFileMongoDBEnv, Value: path.Join(util.PvcMountPathLogs, "mongodb.log")})
	envVars = append(envVars, corev1.EnvVar{Name: LogFileAgentMonitoringEnv, Value: path.Join(util.PvcMountPathLogs, "monitoring-agent.log")})
	envVars = append(envVars, corev1.EnvVar{Name: LogFileAgentBackupEnv, Value: path.Join(util.PvcMountPathLogs, "backup-agent.log")})

	return envVars
}

// staticContainersEnvVars returns the architecture value the launcher and the agent read from the pod environment.
func staticContainersEnvVars(usesProxy bool) []corev1.EnvVar {
	// Legacy static keeps the historical "true" value. Static-ga uses its own value.
	value := "true"
	if usesProxy {
		value = string(architectures.StaticGA)
	}
	return []corev1.EnvVar{{Name: StaticContainersArchitectureEnv, Value: value}}
}

func getAuditLogEnvVar(additionalMongodConfig *mdbv1.AdditionalMongodConfig) corev1.EnvVar {
	auditLogFile := path.Join(util.PvcMountPathLogs, "mongodb-audit.log")
	if additionalMongodConfig != nil {
		if auditLogMap := maputil.ReadMapValueAsMap(additionalMongodConfig.ToMap(), "auditLog"); auditLogMap != nil {
			auditLogDestination := maputil.ReadMapValueAsString(auditLogMap, "destination")
			auditLogFilePath := maputil.ReadMapValueAsString(auditLogMap, "path")
			if auditLogDestination == "file" && len(auditLogFile) > 0 {
				auditLogFile = auditLogFilePath
			}
		}
	}

	return corev1.EnvVar{Name: LogFileMongoDBAuditEnv, Value: auditLogFile}
}

func getAutomationLogEnvVars(parameters mdbv1.StartupParameters) []corev1.EnvVar {
	automationLogFile := path.Join(util.PvcMountPathLogs, "automation-agent.log")
	if logFileValue, ok := AgentSettingsOverrides(parameters)["logFile"]; ok && len(logFileValue) > 0 {
		automationLogFile = logFileValue
	}

	logFileDir, logFileName := path.Split(automationLogFile)
	logFileExt := path.Ext(logFileName)
	logFileWithoutExt := logFileName[0 : len(logFileName)-len(logFileExt)]

	verboseLogFile := fmt.Sprintf("%s%s-verbose%s", logFileDir, logFileWithoutExt, logFileExt)
	return []corev1.EnvVar{
		{Name: LogFileAutomationAgentVerboseEnv, Value: verboseLogFile},
		{Name: LogFileAutomationAgentEnv, Value: automationLogFile},
	}
}

// databaseScriptsVolumeMount constructs the VolumeMount for the Database scripts
// this should be readonly for the Database, and not read only for the init container.
func databaseScriptsVolumeMount(readOnly bool) corev1.VolumeMount {
	return corev1.VolumeMount{
		Name:      PvcNameDatabaseScripts,
		MountPath: PvcMountPathScripts,
		ReadOnly:  readOnly,
	}
}

// buildDatabaseInitContainer builds the container specification for mongodb-enterprise-init-database image
func buildDatabaseInitContainer(initDatabaseImage string, volumeMounts []corev1.VolumeMount) container.Modification {
	_, configureContainerSecurityContext := podtemplatespec.WithDefaultSecurityContextsModifications()

	return container.Apply(
		container.WithName(InitDatabaseContainerName),
		container.WithImage(initDatabaseImage),
		container.WithVolumeMounts(volumeMounts),
		configureContainerSecurityContext,
	)
}

func databaseEnvVars(opts DatabaseStatefulSetOptions) []corev1.EnvVar {
	podVars := opts.PodVars
	if podVars == nil {
		return []corev1.EnvVar{}
	}
	vars := []corev1.EnvVar{
		{
			Name:  util.EnvVarBaseUrl,
			Value: podVars.BaseURL,
		},
		{
			Name:  util.EnvVarUser,
			Value: podVars.User,
		},
	}

	if opts.CustomAgentURL != "" {
		zap.S().Debugf("using a custom agent URL: %s", opts.CustomAgentURL)
		vars = append(vars, corev1.EnvVar{Name: util.EnvVarCustomAgentURL, Value: opts.CustomAgentURL})
	}

	if agentVersion := os.Getenv(util.EnvVarAgentVersion); agentVersion != "" { // nolint:forbidigo
		zap.S().Debugf("using a custom agent version from operator env: %s", agentVersion)
		vars = append(vars, corev1.EnvVar{Name: util.EnvVarAgentVersion, Value: agentVersion})
	} else if opts.ExternalAgentVersion != "" {
		// Non-static pods download the agent
		zap.S().Debugf("using external agent version for: %s", opts.ExternalAgentVersion)
		vars = append(vars, corev1.EnvVar{Name: util.EnvVarAgentVersion, Value: opts.ExternalAgentVersion})
	}

	// The agent extracts MongoDB binaries and places the keyfile under this directory. It must match
	// the volume mount path (see GetNonPersistentAgentVolumeMounts) and options.downloadBase in the
	// automation config, in both static and non-static architectures.
	// Only set the env var when it differs from the launcher's default (see agent-launcher.sh),
	// which matches util.DefaultPvcMmsMountPath.
	if downloadBase := opts.GetDownloadBase(); downloadBase != util.DefaultPvcMmsMountPath {
		vars = append(vars, corev1.EnvVar{Name: DownloadBaseEnv, Value: downloadBase})
	}

	// append any additional env vars specified.
	vars = append(vars, opts.ExtraEnvs...)

	return vars
}

func DatabaseLivenessProbe() probes.Modification {
	return databaseLivenessProbe(databaseLivenessProbeCommand)
}

// staticGAAgentLivenessProbe keeps the pod alive while the agent runs. It does not prove that mongod is alive: the
// proxy starts mongod only after the agent asks for it, so a liveness check of mongod would restart the pod during
// that window. The agent reports a dead mongod through its own status and readiness.
func staticGAAgentLivenessProbe() probes.Modification {
	return databaseLivenessProbe(staticDatabaseLivenessProbeCmd)
}

// staticGAAgentStartupProbe uses the liveness script, as DatabaseStartupProbe does for the shared agent container.
func staticGAAgentStartupProbe() probes.Modification {
	return databaseStartupProbe(staticDatabaseLivenessProbeCmd)
}

func staticGAAgentReadinessProbe() probes.Modification {
	return databaseReadinessProbe(staticDatabaseReadinessProbeCmd)
}

func databaseLivenessProbe(command string) probes.Modification {
	return probes.Apply(
		probes.WithExecCommand([]string{command}),
		probes.WithInitialDelaySeconds(10),
		probes.WithTimeoutSeconds(30),
		probes.WithPeriodSeconds(30),
		probes.WithSuccessThreshold(1),
		probes.WithFailureThreshold(6),
	)
}

func DatabaseReadinessProbe() probes.Modification {
	return databaseReadinessProbe(databaseReadinessProbeCommand)
}

func databaseReadinessProbe(command string) probes.Modification {
	return probes.Apply(
		probes.WithExecCommand([]string{command}),
		probes.WithFailureThreshold(4),
		probes.WithInitialDelaySeconds(5),
		probes.WithPeriodSeconds(5),
	)
}

func DatabaseStartupProbe() probes.Modification {
	return databaseStartupProbe(databaseLivenessProbeCommand)
}

func databaseStartupProbe(command string) probes.Modification {
	return probes.Apply(
		probes.WithExecCommand([]string{command}),
		probes.WithInitialDelaySeconds(1),
		probes.WithTimeoutSeconds(30),
		probes.WithPeriodSeconds(20),
		probes.WithSuccessThreshold(1),
		probes.WithFailureThreshold(10),
	)
}

// TODO: temprorary duplication to avoid circular imports
func NewDefaultPodSpecWrapper(podSpec mdbv1.MongoDbPodSpec) *mdbv1.PodSpecWrapper {
	return &mdbv1.PodSpecWrapper{
		MongoDbPodSpec: podSpec,
		Default:        newDefaultPodSpec(),
	}
}

func newDefaultPodSpec() mdbv1.MongoDbPodSpec {
	podSpecWrapper := mdbv1.NewEmptyPodSpecWrapperBuilder().
		SetPodAntiAffinityTopologyKey(util.DefaultAntiAffinityTopologyKey).
		SetSinglePersistence(mdbv1.NewPersistenceBuilder(util.DefaultMongodStorageSize)).
		SetMultiplePersistence(mdbv1.NewPersistenceBuilder(util.DefaultMongodStorageSize),
			mdbv1.NewPersistenceBuilder(util.DefaultJournalStorageSize),
			mdbv1.NewPersistenceBuilder(util.DefaultLogsStorageSize)).
		Build()

	return podSpecWrapper.MongoDbPodSpec
}

// GetNonPersistentMongoDBVolumeMounts returns two arrays of non-persistent, empty volumes and corresponding mounts for the database container.
func GetNonPersistentMongoDBVolumeMounts(volumes []corev1.Volume, volumeMounts []corev1.VolumeMount) ([]corev1.Volume, []corev1.VolumeMount) {
	volumes = append(volumes, statefulset.CreateVolumeFromEmptyDir(util.PvcNameData))

	volumeMounts = append(volumeMounts, statefulset.CreateVolumeMount(util.PvcNameData, util.PvcMountPathData, statefulset.WithSubPath(util.PvcNameData)))
	volumeMounts = append(volumeMounts, statefulset.CreateVolumeMount(util.PvcNameData, util.PvcMountPathJournal, statefulset.WithSubPath(util.PvcNameJournal)))
	volumeMounts = append(volumeMounts, statefulset.CreateVolumeMount(util.PvcNameData, util.PvcMountPathLogs, statefulset.WithSubPath(util.PvcNameLogs)))

	return volumes, volumeMounts
}

// GetNonPersistentAgentVolumeMounts returns two arrays of non-persistent, empty volumes and corresponding mounts for the Agent container.
func GetNonPersistentAgentVolumeMounts(volumes []corev1.Volume, volumeMounts []corev1.VolumeMount, downloadBase string) ([]corev1.Volume, []corev1.VolumeMount) {
	volumes = append(volumes, statefulset.CreateVolumeFromEmptyDir(util.PvMms))

	// The agent reads and writes into its own directory. It also contains a subdirectory called downloads.
	// This one is published by the Dockerfile
	volumeMounts = append(volumeMounts, statefulset.CreateVolumeMount(util.PvMms, downloadBase, statefulset.WithSubPath(util.PvcMms)))

	// Runtime data for MMS
	volumeMounts = append(volumeMounts, statefulset.CreateVolumeMount(util.PvMms, util.PvcMmsHomeMountPath, statefulset.WithSubPath(util.PvcMmsHome)))

	volumeMounts = append(volumeMounts, statefulset.CreateVolumeMount(util.PvMms, util.PvcMountPathTmp, statefulset.WithSubPath(util.PvcNameTmp)))

	return volumes, volumeMounts
}
