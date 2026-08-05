package operator

import (
	corev1 "k8s.io/api/core/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/construct"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
)

// CurrentAgentAuthMechanism will assign the given value as the current authentication mechanism.
func CurrentAgentAuthMechanism(mode string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.CurrentAgentAuthMode = mode
	}
}

// PodEnvVars will assign the given env vars which will used during StatefulSet construction.
func PodEnvVars(vars *env.PodEnvVars) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.PodVars = vars
	}
}

// WithExternalAgentVersion sets MDB_AGENT_VERSION for non-static database pods when non-empty
func WithExternalAgentVersion(version string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.ExternalAgentVersion = version
	}
}

// WithAgentCertPath sets the absolute path to the agent PEM (Ops Manager autoPEMKeyFilePath and volume layout).
func WithAgentCertPath(path string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.AgentCertPath = path
	}
}

// WithAgentCredentialHash sets the hash of the key the agent reads at startup, so rotating it rolls the pods.
func WithAgentCredentialHash(hash string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.AgentCredentialHash = hash
	}
}

// WithVaultInjectedAgentAPIKey leaves out the Kubernetes key Secret volume when a Vault client injects the key.
func WithVaultInjectedAgentAPIKey(injected bool) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.VaultInjectsAgentAPIKey = injected
	}
}

// Replicas will set the given number of replicas when building a StatefulSet.
func Replicas(replicas int) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.Replicas = replicas
	}
}

func StatefulSetNameOverride(statefulSetNameOverride string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.StatefulSetNameOverride = statefulSetNameOverride
	}
}

func ServiceName(serviceName string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.ServiceName = serviceName
	}
}

func ServiceAccountName(serviceAccountName string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.ServiceAccountName = serviceAccountName
	}
}

// CertificateHash will assign the given CertificateHash during StatefulSet construction.
func CertificateHash(hash string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.CertificateHash = hash
	}
}

// AgentCertHash will assign the given AgentCertHash during StatefulSet construction.
func AgentCertHash(hash string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.AgentCertHash = hash
	}
}

// InternalClusterHash will assign the given InternalClusterHash during StatefulSet construction.
func InternalClusterHash(hash string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.InternalClusterHash = hash
	}
}

// ManagedServerCABundleHash sets the operator-managed server CA bundle hash the members trust.
func ManagedServerCABundleHash(hash string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.ManagedServerCABundleHash = hash
	}
}

// ManagedClientCABundleHash sets the operator-managed client CA bundle hash the members mount.
func ManagedClientCABundleHash(hash string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.ManagedClientCABundleHash = hash
	}
}

func PrometheusTLSCertHash(hash string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.PrometheusTLSCertHash = hash
	}
}

// WithLabels will assign the provided labels during the statefulset construction
func WithLabels(labels map[string]string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.Labels = labels
	}
}

// WithStsLabels will assign the provided labels during the statefulset construction
func WithStsLabels(labels map[string]string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.StsLabels = labels
	}
}

// WithVaultConfig sets the vault configuration to extract annotations for the statefulset.
func WithVaultConfig(config vault.VaultConfiguration) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.VaultConfig = config
	}
}

func WithAdditionalMongodConfig(additionalMongodConfig *mdbv1.AdditionalMongodConfig) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.AdditionalMongodConfig = additionalMongodConfig
	}
}

func WithDefaultConfigSrvStorageSize() func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.PodSpec.Default.Persistence.SingleConfig.Storage = util.DefaultConfigSrvStorageSize
	}
}

// WithInitDatabaseNonStaticImage sets the InitDatabaseImage field.
func WithInitDatabaseNonStaticImage(image string) func(*construct.DatabaseStatefulSetOptions) {
	return func(opts *construct.DatabaseStatefulSetOptions) {
		opts.InitDatabaseImage = image
	}
}

// WithDatabaseNonStaticImage sets the DatabaseNonStaticImage field.
func WithDatabaseNonStaticImage(image string) func(*construct.DatabaseStatefulSetOptions) {
	return func(opts *construct.DatabaseStatefulSetOptions) {
		opts.DatabaseNonStaticImage = image
	}
}

// WithMongodbImage sets the MongodbImage field.
func WithMongodbImage(image string) func(*construct.DatabaseStatefulSetOptions) {
	return func(opts *construct.DatabaseStatefulSetOptions) {
		opts.MongodbImage = image
	}
}

// WithAgentImage sets the AgentImage field.
func WithAgentImage(image string) func(*construct.DatabaseStatefulSetOptions) {
	return func(opts *construct.DatabaseStatefulSetOptions) {
		opts.AgentImage = image
	}
}

// WithCustomAgentURL sets the CustomAgentURL field.
func WithCustomAgentURL(url string) func(*construct.DatabaseStatefulSetOptions) {
	return func(opts *construct.DatabaseStatefulSetOptions) {
		opts.CustomAgentURL = url
	}
}

func WithAgentDebug(debug bool) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.AgentDebug = debug
	}
}

func WithAgentDebugImage(debugImage string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.AgentDebugImage = debugImage
	}
}

func WithDefaultArchitecture(defaultArchitecture architectures.DefaultArchitecture) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.DefaultArchitecture = defaultArchitecture
	}
}

func WithMongodbProxyImage(image string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.MongodbProxyImage = image
	}
}

func WithImagePullPolicy(policy corev1.PullPolicy) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.ImagePullPolicy = policy
	}
}

func WithProxyEnvPropagation(propagateProxyEnv bool) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.PropagateProxyEnv = propagateProxyEnv
	}
}

func WithStsAnnotations(annotations map[string]string) func(options *construct.DatabaseStatefulSetOptions) {
	return func(options *construct.DatabaseStatefulSetOptions) {
		options.Annotations = annotations
	}
}
