package util

import (
	"time"
)

const (
	// MongoDbStandaloneController name of the Standalone controller
	MongoDbStandaloneController = "mongodbstandalone-controller"

	// MongoDbReplicaSetController name of the ReplicaSet controller
	MongoDbReplicaSetController = "mongodbreplicaset-controller"

	// MongoDbMultiClusterController is the name of the MongoDB Multi controller
	MongoDbMultiClusterController = "mongodbmulticluster-controller"

	// MongoDbMultiReplicaSetController name of the multi-cluster ReplicaSet controller
	MongoDbMultiReplicaSetController = "mongodbmultireplicaset-controller"

	// MongoDbShardedClusterController name of the ShardedCluster controller
	MongoDbShardedClusterController = "mongodbshardedcluster-controller"

	// MongoDbUserController name of the MongoDBUser controller
	MongoDbUserController = "mongodbuser-controller"

	// MongoDbOpsManagerController name of the OpsManager controller
	MongoDbOpsManagerController = "opsmanager-controller"

	// MongoDbSearchController name of the MongoDBSearch controller
	MongoDbSearchController = "mongodbsearch-controller"

	// Kinds
	ClusterMongoDBRoleKind = "ClusterMongoDBRole"

	// Ops manager config map and secret variables
	OmBaseUrl         = "baseUrl"
	OmOrgId           = "orgId"
	OmProjectName     = "projectName"
	OldOmPublicApiKey = "publicApiKey"
	OldOmUser         = "user"
	OmPublicApiKey    = "publicKey"
	OmPrivateKey      = "privateKey"
	OmAgentApiKey     = "agentApiKey"
	OmCredentials     = "credentials"

	// SSLRequireValidMMSServerCertificates points at the string name of the
	// same name variable in OM configuration passed in the "Project" config
	SSLRequireValidMMSServerCertificates = "sslRequireValidMMSServerCertificates"

	// SSLTrustedMMSServerCertificate points at the string name of the
	// same name variable in OM configuration passed in the "Project" config
	SSLTrustedMMSServerCertificate = "sslTrustedMMSServerCertificate"

	// SSLMMSCAConfigMap indicates the name of the ConfigMap that stores the
	// CA certificate used to sign the MMS TLS certificate
	SSLMMSCAConfigMap = "sslMMSCAConfigMap"

	// UseCustomCAConfigMap flags the operator to try to generate certificates
	// (if false) or to not generate them (if true).
	UseCustomCAConfigMap = "useCustomCA"

	// CaCertMMS is the name of the CA file provided for MMS.
	CaCertMMS = "mms-ca.crt"

	// Env variables names for pods
	EnvVarBaseUrl   = "BASE_URL"
	EnvVarProjectId = "GROUP_ID"
	EnvVarUser      = "USER_LOGIN"
	EnvVarLogLevel  = "LOG_LEVEL"

	// EnvVarDebug is used to decide whether we want to start the agent in debug mode
	EnvVarDebug            = "MDB_AGENT_DEBUG"
	EnvVarDebugImage       = "MDB_AGENT_DEBUG_IMAGE"
	EnvVarAgentVersion     = "MDB_AGENT_VERSION"
	EnvVarCustomAgentURL   = "MDB_CUSTOM_AGENT_URL"
	EnvVarMultiClusterMode = "MULTI_CLUSTER_MODE"
	InfraRevisionEnv       = "MONGODB_AGENT_INFRA_REVISION"

	// EnvVarSSLRequireValidMMSCertificates bla bla
	EnvVarSSLRequireValidMMSCertificates = "SSL_REQUIRE_VALID_MMS_CERTIFICATES"

	// EnvVarSSLTrustedMMSServerCertificate env variable will point to where the CA cert is mounted.
	EnvVarSSLTrustedMMSServerCertificate = "SSL_TRUSTED_MMS_SERVER_CERTIFICATE"

	// Pod/StatefulSet specific constants
	OperatorName                   = "mongodb-kubernetes-operator"
	LegacyOperatorName             = "mongodb-enterprise-operator" // Still used for some selectors and labels
	OperatorLabelName              = "controller"
	OperatorLabelValue             = LegacyOperatorName
	OpsManagerContainerName        = "mongodb-ops-manager"
	BackupDaemonContainerName      = "mongodb-backup-daemon"
	DatabaseContainerName          = "mongodb-enterprise-database"
	AgentContainerName             = "mongodb-agent"
	MongodbContainerName           = "mongod"
	ReporterContainerName          = "mongodb-reporter"
	AgentContainerUtilitiesName    = "mongodb-agent-operator-utilities"
	InitOpsManagerContainerName    = "mongodb-kubernetes-init-ops-manager"
	PvcNameData                    = "data"
	PvcMountPathData               = "/data"
	PvcNameJournal                 = "journal"
	PvcMountPathJournal            = "/journal"
	PvcNameLogs                    = "logs"
	PvcMountPathLogs               = "/var/log/mongodb-mms-automation"
	PvcNameHeadDb                  = "head"
	PvcMountPathHeadDb             = "/head/"
	PvcNameTmp                     = "tmp"
	PvcMountPathTmp                = "/tmp"
	PvcMmsHome                     = "mongodb-automation"
	PvcMmsHomeMountPath            = "/mongodb-automation"
	CAFilePathInContainer          = PvcMmsHomeMountPath + "/ca.pem"
	PEMKeyFilePathInContainer      = PvcMmsHomeMountPath + "/server.pem"
	KMIPSecretsHome                = "/mongodb-ops-manager/kmip" //nolint
	KMIPServerCAHome               = KMIPSecretsHome + "/server"
	KMIPClientSecretsHome          = KMIPSecretsHome + "/client"
	KMIPServerCAName               = "kmip-server"
	KMIPClientSecretNamePrefix     = "kmip-client-" //nolint
	KMIPCAFileInContainer          = KMIPServerCAHome + "/ca.pem"
	PvcMms                         = "mongodb-mms-automation"
	DefaultPvcMmsMountPath         = "/var/lib/mongodb-mms-automation"
	PvMms                          = "agent"
	AgentDownloadsDir              = DefaultPvcMmsMountPath + "/downloads"
	AgentAuthenticationKeyfilePath = DefaultPvcMmsMountPath + "/keyfile"
	AutomationConfigFilePath       = PvcMountPathData + "/automation-mongod.conf"
	MongosConfigFileDirPath        = DefaultPvcMmsMountPath + "/workspace"

	MmsPemKeyFileDirInContainer  = "/opt/mongodb/mms/secrets"
	AppDBMmsCaFileDirInContainer = "/opt/mongodb/mms/ca/"

	AutomationAgentName = "mms-automation-agent"
	// AgentCertMountPath defines where in the Pod the ca cert will be mounted.
	AgentCertMountPath = PvcMmsHomeMountPath + "/" + AgentSecretName

	// Agent startup settings file, shared by the Enterprise and Community operators.
	AgentSettingsFileName = "automation-agent.conf"
	AgentSettingsVolume   = "agent-settings"
	AgentSettingsPath     = "/etc/mongodb-agent"
	AgentSettingsHash     = "mongodb.com/agent-startup-config-hash"

	// Key used in concatenated pem secrets to denote the hash of the latest certificate
	LatestHashSecretKey   = "latestHash"
	PreviousHashSecretKey = "previousHash"

	RunAsUser = 2000
	FsGroup   = 2000

	// Service accounts
	OpsManagerServiceAccount       = "mongodb-kubernetes-ops-manager"
	MongoDBServiceAccount          = "mongodb-kubernetes-database-pods"
	MetricsForwarderServiceAccount = "mongodb-kubernetes-metrics-forwarder"

	// Authentication
	AgentSecretName                   = "agent-certs"
	AutomationConfigX509Option        = "MONGODB-X509"
	AutomationConfigLDAPOption        = "PLAIN"
	AutomationConfigScramSha256Option = "SCRAM-SHA-256"
	AutomationConfigScramSha1Option   = "MONGODB-CR"
	AutomationConfigOIDCOption        = "MONGODB-OIDC"
	AutomationAgentUserName           = "mms-automation-agent"
	RequireClientCertificates         = "REQUIRE"
	OptionalClientCertficates         = "OPTIONAL"
	ClusterFileName                   = "clusterfile"
	InternalClusterAuthMountPath      = PvcMmsHomeMountPath + "/cluster-auth/"
	DefaultUserDatabase               = "admin"
	X509                              = "X509"
	SCRAM                             = "SCRAM"
	SCRAMSHA1                         = "SCRAM-SHA-1"
	MONGODBCR                         = "MONGODB-CR"
	SCRAMSHA256                       = "SCRAM-SHA-256"
	LDAP                              = "LDAP"
	OIDC                              = "OIDC"
	MinimumScramSha256MdbVersion      = "4.0.0"

	// pprof variables
	OperatorPprofEnabledEnv  = "MDB_OPERATOR_PPROF_ENABLED"
	OperatorPprofPortEnv     = "MDB_OPERATOR_PPROF_PORT"
	OperatorPprofDefaultPort = 10081

	// these were historically used and constituted a security issue—if set they should be changed
	InvalidKeyFileContents         = "DUMMYFILE"
	InvalidAutomationAgentPassword = "D9XK2SfdR2obIevI9aKsYlVH" //nolint //Part of the algorithm

	// AutomationAgentWindowsKeyFilePath is the default path for the windows key file. This is never
	// used, but we want to keep it the default value so it is is possible to add new users without modifying
	// it. Ops Manager will attempt to reset this value to the default if new MongoDB users are added
	// when x509 auth is enabled
	AutomationAgentWindowsKeyFilePath = "%SystemDrive%\\MMSAutomation\\versions\\keyfile"

	// AutomationAgentKeyFilePathInContainer is the default path of the keyfile and should be
	// kept as is for the same reason as above
	AutomationAgentKeyFilePathInContainer = DefaultPvcMmsMountPath + "/keyfile"

	// Operator Env configuration properties. Please note that when adding environment variables to this list,
	// make sure you append them to util.go:PrintEnvVars function's `printableEnvPrefixes` if you need the
	// new variable to be printed at operator start.
	MongodbRepoUrlEnv = "MONGODB_REPO_URL"
	MongodbImageEnv   = "MONGODB_IMAGE"

	OpsManagerImageUrl               = "OPS_MANAGER_IMAGE_REPOSITORY"
	InitOpsManagerImageUrl           = "INIT_OPS_MANAGER_IMAGE_REPOSITORY"
	InitOpsManagerVersion            = "INIT_OPS_MANAGER_VERSION"
	InitDatabaseImageUrlEnv          = "INIT_DATABASE_IMAGE_REPOSITORY"
	OpsManagerPullPolicy             = "OPS_MANAGER_IMAGE_PULL_POLICY"
	NonStaticDatabaseEnterpriseImage = "MONGODB_ENTERPRISE_DATABASE_IMAGE"
	ImagePullPolicyEnv               = "IMAGE_PULL_POLICY"
	ImagePullSecrets                 = "IMAGE_PULL_SECRETS" //nolint
	OmOperatorEnv                    = "OPERATOR_ENV"
	MemberListConfigMapName          = OperatorName + "-member-list"
	OperatorClusterNameEnv           = "OPERATOR_CLUSTER_NAME"
	BackupDisableWaitSecondsEnv      = "BACKUP_WAIT_SEC"
	BackupDisableWaitRetriesEnv      = "BACKUP_WAIT_RETRIES"
	BackupStartDelaySecondsEnv       = "MDB_BACKUP_START_DELAY_SECONDS"
	// OperatorImageEnv is the MDB-prefixed env var for the full operator image reference (registry/name:tag or digest).
	// The connectivity-validator binary is compiled into the same image, so migration dry-run Jobs use this ref.
	OperatorImageEnv          = "MDB_OPERATOR_IMAGE"
	ManagedSecurityContextEnv = "MANAGED_SECURITY_CONTEXT"
	CurrentNamespace          = "NAMESPACE"
	OperatorNameEnv           = "OPERATOR_NAME"
	// OperatorPodNameEnv is injected via the Downward API and lets the operator read its own pod.
	OperatorPodNameEnv            = "POD_NAME"
	WatchNamespace                = "WATCH_NAMESPACE"
	OpsManagerMonitorAppDB        = "OPS_MANAGER_MONITOR_APPDB"
	MongodbCommunityAgentImageEnv = "MDB_COMMUNITY_AGENT_IMAGE"
	AgentImageUrlEnv              = "MDB_AGENT_IMAGE_REPOSITORY"
	AgentImageUrlDefault          = "quay.io/mongodb/mongodb-agent"
	AgentImageEnv                 = "AGENT_IMAGE"

	// MongodbProxyImageEnv is the full reference (registry/name:tag or digest) of the mongodb-proxy image.
	// The image is mounted as an OCI image volume into the container that runs mongod/mongos.
	MongodbProxyImageEnv = "MDB_MONGODB_PROXY_IMAGE"

	// MongodbReporterImageEnv is the full reference of the mongodb-reporter image, the sidecar that publishes the
	// agent state on its pod in headless deployments.
	MongodbReporterImageEnv = "MDB_MONGODB_REPORTER_IMAGE"

	MdbWebhookRegisterConfigurationEnv = "MDB_WEBHOOK_REGISTER_CONFIGURATION"
	MdbWebhookPortEnv                  = "MDB_WEBHOOK_PORT"
	MdbWebhookNameEnv                  = "MDB_WEBHOOK_NAME"

	MaxConcurrentReconcilesEnv = "MDB_MAX_CONCURRENT_RECONCILES"

	// This default for the healthy streak is also configured in the values.yaml file.
	// It should always be consistent with the default in the helm chart. Always change both.
	DefaultRequiredHealthyStreak = 5
	RequiredHealthyStreakEnv     = "MDB_MEMBER_CLUSTER_REQUIRED_HEALTHY_STREAK"

	// Search environment variables
	SearchRepoURLEnv         = "MDB_SEARCH_REPO_URL"
	SearchNameEnv            = "MDB_SEARCH_NAME"
	SearchVersionEnv         = "MDB_SEARCH_VERSION"
	EnvoyImageEnv            = "MDB_ENVOY_IMAGE"
	MetricsForwarderImageEnv = "MDB_SEARCH_METRICS_FORWARDER_IMAGE"

	// VoyageAI environment variables
	VoyageAIRepoURLEnv = "MDB_VOYAGEAI_REPO_URL"

	// Different default configuration values
	DefaultMongodStorageSize           = "16G"
	DefaultConfigSrvStorageSize        = "5G"
	DefaultJournalStorageSize          = "1G" // maximum size for single journal file is 100Mb, journal files are removed soon after checkpoints
	DefaultLogsStorageSize             = "3G"
	DefaultHeadDbStorageSize           = "32G"
	DefaultMemoryAppDB                 = "500M"
	DefaultMemoryOpsManager            = "5G"
	DefaultAntiAffinityTopologyKey     = "kubernetes.io/hostname"
	MongoDbDefaultPort                 = 27017
	OpsManagerDefaultPortHTTP          = 8080
	OpsManagerDefaultPortHTTPS         = 8443
	DefaultBackupDisableWaitSeconds    = "3"
	DefaultBackupDisableWaitRetries    = "30" // 30 * 3 = 90 seconds, should be ok for backup job to terminate
	DefaultBackupStartDelaySeconds     = 60   // 60 seconds delay to avoid race condition between OM topology discovery and backup enablement
	DefaultPodTerminationPeriodSeconds = 600  // 10 min. Keep this in sync with 'cleanup()' function in agent-launcher-lib.sh
	DefaultK8sCacheRefreshTimeSeconds  = 2
	OpsManagerMonitorAppDBDefault      = true

	// S3 constants
	S3AccessKey             = "accessKey"
	S3SecretKey             = "secretKey"
	DefaultS3MaxConnections = 50

	// Ops Manager related constants
	OmPropertyPrefix                   = "OM_PROP_"
	MmsJvmParamEnvVar                  = "CUSTOM_JAVA_MMS_UI_OPTS"
	BackupDaemonJvmParamEnvVar         = "CUSTOM_JAVA_DAEMON_OPTS"
	GenKeyPath                         = "/mongodb-ops-manager/.mongodb-mms"
	LatestOmVersion                    = "5.0"
	AppDBAutomationConfigKey           = "cluster-config.json"
	DefaultAppDbPasswordKey            = "password"
	DefaultOpsManagerLicenseKey        = "license"
	DefaultOpsManagerReleaseReceiptKey = "release-receipt"
	AppDbConnectionStringKey           = "connectionString"
	AppDbProjectIdKey                  = "projectId"
	// Immutable backups were introduced in 8.0.19
	// This variable is used for validating the OM version when an s3 store with object lock is configured
	MinimumVersionImmutableBackup = "8.0.19"

	// S3 object lock retention settings (objectRetentionDays/objectRetentionMode) were
	// introduced in 8.0.27; older versions reject them with INVALID_ATTRIBUTE.
	// This variable is used both for validating the OM version when retention is configured
	// and for omitting the fields from the OM API payload on older versions.
	MinimumVersionS3ObjectLockRetention = "8.0.27"

	// S3 Object Lock for OpLog stores (objectLockEnabled and the retention fields on
	// spec.backup.s3OpLogStores) was introduced in 8.0.28 — later than for snapshot
	// stores (8.0.19/8.0.27). Older versions reject objectLockEnabled on the OpLog S3
	// config endpoint with INVALID_ATTRIBUTE.
	MinimumVersionS3OpLogObjectLock = "8.0.28"

	// From these versions (CLOUDP-470804), Ops Manager reads the S3 Object Lock settings from
	// the bucket, ignores objectLockEnabled and the retention fields, and accepts
	// portableBackupEnabled. 9.0.0 and 9.0.1 predate the change.
	MinimumVersionS3BucketDerivedObjectLock80 = "8.0.28"
	MinimumVersionS3BucketDerivedObjectLock90 = "9.0.2"

	// Below is a list of non-persistent PV and PVCs for OpsManager
	OpsManagerPvcNameData       = "data"
	OpsManagerPvcNameConf       = "conf"
	OpsManagerPvcMountPathConf  = "/mongodb-ops-manager/conf"
	OpsManagerPvcNameLogs       = "logs"
	OpsManagerPvcMountPathLogs  = "/mongodb-ops-manager/logs"
	OpsManagerPvcNameTmp        = "tmp-ops-manager"
	OpsManagerPvcMountPathTmp   = "/mongodb-ops-manager/tmp"
	OpsManagerPvcNameDownloads  = "mongodb-releases"
	OpsManagerPvcMountDownloads = "/mongodb-ops-manager/mongodb-releases"
	OpsManagerPvcNameEtc        = "etc-ops-manager"
	OpsManagerPvcMountPathEtc   = "/etc/mongodb-mms"

	OpsManagerPvcLogBackNameVolume = "logback-volume"
	OpsManagerPvcLogbackMountPath  = "/mongodb-ops-manager/conf-template/logback.xml"
	OpsManagerPvcLogbackSubPath    = "logback.xml"

	OpsManagerPvcLogBackAccessNameVolume = "logback-access-volume"
	OpsManagerPvcLogbackAccessMountPath  = "/mongodb-ops-manager/conf-template/logback-access.xml"
	OpsManagerPvcLogbackAccessSubPath    = "logback-access.xml"

	// Ops Manager configuration properties
	MmsCentralUrlPropKey = "mms.centralUrl"
	MmsMongoUri          = "mongo.mongoUri"
	MmsMongoSSL          = "mongo.ssl"
	MmsMongoCA           = "mongodb.ssl.CAFile"
	MmsFeatureControls   = "mms.featureControls.enable"
	MmsVersionsDirectory = "automation.versions.directory"
	MmsPEMKeyFile        = "mms.https.PEMKeyFile"
	BrsQueryablePem      = "brs.queryable.pem"

	// SecretVolumeMountPath defines where in the Pod will be the secrets
	// object mounted.
	SecretVolumeMountPath = "/var/lib/mongodb-automation/secrets" //nolint

	SecretVolumeMountPathPrometheus = SecretVolumeMountPath + "/prometheus"

	TLSCertMountPath = PvcMmsHomeMountPath + "/tls"
	TLSCaMountPath   = PvcMmsHomeMountPath + "/tls/ca"
	// TLSClusterCaMountPath is where the operator-owned client-category CA bundle
	// ConfigMap is mounted in managed-certificate mode. Wired to mongod's
	// net.tls.clusterCAFile.
	TLSClusterCaMountPath = PvcMmsHomeMountPath + "/tls/clusterca"

	// Annotation keys used by the operator
	LastAchievedSpec                = "mongodb.com/v1.lastSuccessfulConfiguration"
	LastAchievedRsMemberIds         = "mongodb.com/v1.lastAchievedRsMemberIds"
	LastConfiguredRoles             = "mongodb.com/v1.lastConfiguredRoles"
	LicenseRotateIdentityAnnotation = "mongodb.com/license-rotate-identity"
	LicenseRecomputeAnnotation      = "mongodb.com/license-recompute"

	// Migration annotation keys. MigrationDryRunAnnotation triggers migration dry-run mode: when set to "true"
	// on a MongoDB CR, the operator launches a connectivity validation Job instead of performing the
	// normal reconciliation that would write to Ops Manager or modify StatefulSets.
	// MigrateToolVersionAnnotation records the version of the import tool that generated the resource.
	MigrationDryRunAnnotation    = "mongodb.com/migration-dry-run"
	MigrateToolVersionAnnotation = "mongodb.com/migrate-tool-version"

	// PrunePreviousCAAnnotation asks the operator to drop the CAs that it retains in the managed CA
	// trust bundles from previously published bundles after a CA rotation. Accepted values are "true"
	// (both categories), "server" or "client" (only that category); any other value is ignored.
	// On a MongoDBOpsManager the accepted values are "true" or a comma-separated list of
	// "om", "appdb", "backup".
	PrunePreviousCAAnnotation = "mongodb.com/prune-previous-ca"

	// CABundlePublishedAtAnnotation records, as RFC3339 in UTC, when the latest contents of an
	// operator-managed CA trust bundle were published to its ConfigMap. Consumers that read the
	// bundle from a fixed file path in a mounted ConfigMap wait until the kubelet has had time to
	// propagate the update before they act on the new bundle.
	CABundlePublishedAtAnnotation = "mongodb.com/ca-bundle-published-at"

	// DisableReconciliationAnnotation when set to "true" on a CR, short-circuits
	// the reconciler: it returns Result{} + nil without mutating any owned objects.
	DisableReconciliationAnnotation = "mongodb.com/disable-reconciliation"

	// AppDBMigrationReadyAnnotation marks the internal AppDB StatefulSet as fully detached from
	// the MongoDBOpsManager resource, allowing the referenced MongoDB resource to
	// adopt it (see checkAdoptionGate).
	AppDBMigrationReadyAnnotation = "mongodb.com/appdb-migration-ready"

	// AppDBReverseMigrationReadyAnnotation is the reverse-migration release request: set by the
	// internal AppDB reconciler on a StatefulSet still owned by a MongoDB CR, answered by the
	// MongoDB controller stripping its OwnerReference, and removed at adoption
	// (ensureAppDBStatefulSetOwnership). Removal happens at adoption (not at migration
	// completion), symmetric with the forward direction's consumeAdoptionSignal: from adoption
	// onward the OwnerReference is the authoritative state.
	AppDBReverseMigrationReadyAnnotation = "mongodb.com/appdb-reverse-migration-ready"

	// SecretVolumeName is the name of the volume resource.
	SecretVolumeName = "secret-certs"

	// PrometheusSecretVolumeName
	PrometheusSecretVolumeName = "prometheus-certs"

	// ConfigMapVolumeCAMountPath defines where CA root certs will be
	// mounted in the pod
	ConfigMapVolumeCAMountPath = SecretVolumeMountPath + "/ca"

	// Ops Manager authentication constants
	OpsManagerMongoDBUserName = "mongodb-ops-manager"
	OpsManagerPasswordKey     = "password"

	// Env variables used for testing mostly to decrease waiting time
	PodWaitSecondsEnv = "POD_WAIT_SEC"
	PodWaitRetriesEnv = "POD_WAIT_RETRIES"

	// All others
	OmGroupExternallyManagedTag = "EXTERNALLY_MANAGED_BY_KUBERNETES"
	GenericErrorMessage         = "Something went wrong validating your Automation Config"
	MethodNotAllowed            = "405 (Method Not Allowed)"

	RetryTimeSec = 10

	OfficialEnterpriseServerImageName = "mongodb-enterprise-server"

	MdbAppdbAssumeOldFormat = "MDB_APPDB_ASSUME_OLD_FORMAT"

	UserFinalizer = "mongodb.com/v1.userRemovalFinalizer"

	SearchMetricsForwarderFinalizer = "mongodb.com/v1.searchMongotHostsRemovalFinalizer"

	// The MongoDB finalizers keep their CR until cleanup finishes. Without them,
	// a delete can race a reconcile that re-adds the deployment and leaves SCRAM auth behind.
	MongoDBFinalizer             = "mongodb.com/v1.mongoDBRemovalFinalizer"
	MongoDBMultiClusterFinalizer = "mongodb.com/v1.mongoDBMultiClusterRemovalFinalizer"

	OpsManagerLicenseFinalizer = "mongodb.com/v1.opsManagerLicenseRemovalFinalizer"
)

const (
	MongoDBResourceOwnerLabel             = "mongodb.com/v1.mongodbResourceOwner"
	MongoDBOpsManagerResourceOwnerLabel   = "mongodb.com/v1.mongodbOpsManagerResourceOwner"
	MongoDBMultiClusterResourceOwnerLabel = "mongodbmulticluster"

	// ManagedCertificateOwnerUIDLabel is the label operator-managed certificates put on the objects
	// they create, holding the UID of the resource they were created for.
	ManagedCertificateOwnerUIDLabel = "mongodb.com/v1.managedCertificateOwnerUID"
)

const (
	// ManagedCertificateAllowedIssuersEnv is used to configure the list of issuers that can be used as issuerRef
	// in managed certificate feature. The value is a comma-separated list of "Kind/name"
	// entries (Issuer or ClusterIssuer). An entry without a kind means Issuer. Empty means any
	// issuer is allowed. The helm chart sets it from security.managedCertificate.allowedIssuers helm field.
	ManagedCertificateAllowedIssuersEnv = "MDB_MANAGED_CERTIFICATE_ALLOWED_ISSUERS"
)

var mongoDBOwnerLabels = []string{
	MongoDBResourceOwnerLabel,
	MongoDBOpsManagerResourceOwnerLabel,
	MongoDBMultiClusterResourceOwnerLabel,
}

type OperatorEnvironment string

func (o OperatorEnvironment) String() string {
	return string(o)
}

const (
	OperatorEnvironmentDev   OperatorEnvironment = "dev"
	OperatorEnvironmentProd  OperatorEnvironment = "prod"
	OperatorEnvironmentLocal OperatorEnvironment = "local"
)

// ***** These variables are set at compile time

// OperatorVersion is the version of the current Operator. Important: currently it's empty when the Operator is
// installed for development (using 'make') meaning the Ops Manager/AppDB images deployed won't have
// "operator specific" part of the version tag
var OperatorVersion string

var OfficialMongodbRepoUrls = []string{"docker.io/mongodb", "quay.io/mongodb"}

const (
	TWENTY_FOUR_HOURS = 24 * time.Hour
)

const AlwaysMatchVersionFCV = "AlwaysMatchVersion"
