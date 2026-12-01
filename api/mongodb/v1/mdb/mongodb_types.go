package mdb

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/blang/semver"
	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstring"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/ldap"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	"github.com/mongodb/mongodb-kubernetes/pkg/fcv"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube/annotations"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/env"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/merge"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/scale"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/stringutil"
)

func init() {
	v1.SchemeBuilder.Register(&MongoDB{}, &MongoDBList{})
}

type LogLevel string

type ResourceType string

type TransportSecurity string

const (
	Debug LogLevel = "DEBUG"
	Info  LogLevel = "INFO"
	Warn  LogLevel = "WARN"
	Error LogLevel = "ERROR"
	Fatal LogLevel = "FATAL"
	Trace LogLevel = "TRACE"

	Standalone     ResourceType = "Standalone"
	ReplicaSet     ResourceType = "ReplicaSet"
	ShardedCluster ResourceType = "ShardedCluster"

	StandaloneDeprecationMessage = "Standalone is deprecated and will not be supported in the next major version, migrate to a one member ReplicaSet"

	TransportSecurityNone TransportSecurity = "none"
	TransportSecurityTLS  TransportSecurity = "tls"

	ClusterTopologySingleCluster string = string(v1.DeploymentTopologySingleCluster)
	ClusterTopologyMultiCluster  string = string(v1.DeploymentTopologyMultiCluster)

	OIDCAuthorizationTypeGroupMembership = "GroupMembership"
	OIDCAuthorizationTypeUserID          = "UserID"

	OIDCAuthorizationMethodWorkforceIdentityFederation = "WorkforceIdentityFederation"
	OIDCAuthorizationMethodWorkloadIdentityFederation  = "WorkloadIdentityFederation"

	LabelResourceOwner = util.MongoDBResourceOwnerLabel
)

// MongoDB resources allow you to deploy Standalones, ReplicaSets or SharedClusters
// to your Kubernetes cluster

// +kubebuilder:object:root=true
// +k8s:openapi-gen=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=mongodb,scope=Namespaced,shortName=mdb
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase",description="Current state of the MongoDB deployment."
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".status.version",description="Version of MongoDB server."
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.type",description="The type of MongoDB deployment. One of 'ReplicaSet', 'ShardedCluster' and 'Standalone'."
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="The time since the MongoDB resource was created."
// +kubebuilder:printcolumn:name="ServerCertRenewal",type="string",JSONPath=".status.certificateRenewals.server.renewalTime",priority=1,description="Next automatic renewal of the operator-managed server certificates."
// +kubebuilder:printcolumn:name="ClientCertRenewal",type="string",JSONPath=".status.certificateRenewals.client.renewalTime",priority=1,description="Next automatic renewal of the operator-managed client certificates."
type MongoDB struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +optional
	Status MongoDbStatus `json:"status"`
	Spec   MongoDbSpec   `json:"spec"`
}

func (m *MongoDB) GetDownloadBase() string {
	return m.Spec.GetDownloadBase()
}

func (m *MongoDB) IsAgentImageOverridden() bool {
	if m.Spec.PodSpec.IsAgentImageOverridden() {
		return true
	}

	if m.Spec.ShardPodSpec != nil && m.Spec.ShardPodSpec.IsAgentImageOverridden() {
		return true
	}

	if m.Spec.IsAgentImageOverridden() {
		return true
	}

	return false
}

func isAgentImageOverriden(containers []corev1.Container) bool {
	for _, c := range containers {
		if c.Name == util.AgentContainerName && c.Image != "" {
			return true
		}
	}
	return false
}

func (m *MongoDB) ForcedIndividualScaling() bool {
	// This is so that we don't deploy all kube members at once if there are external members
	// This allows the migration to begin with voting members from the get-go
	// Without this, the deployment will fail if kube members are not set to 0 votes 0 priority
	if len(m.Spec.GetExternalMembers()) > 0 {
		return true
	}
	return false
}

func (m *MongoDB) GetSpec() DbSpec {
	return &m.Spec
}

// OwnerReferenceForMemberCluster returns the owner reference to this MongoDB, or nil in
// multi-cluster mode. Only call this when writing a resource to a member cluster, since
// a cross-cluster ownerReference would cause the GC to orphan the resource immediately.
// For resources written to the central cluster, use kube.BaseOwnerReference directly.
func (m *MongoDB) OwnerReferenceForMemberCluster() []metav1.OwnerReference {
	if m.Spec.IsMultiCluster() {
		return nil
	}
	return kube.BaseOwnerReference(m)
}

func (m *MongoDB) GetProjectConfigMapNamespace() string {
	return m.GetNamespace()
}

func (m *MongoDB) GetCredentialsSecretNamespace() string {
	return m.GetNamespace()
}

func (m *MongoDB) GetProjectConfigMapName() string {
	return m.Spec.GetProject()
}

func (m *MongoDB) GetCredentialsSecretName() string {
	return m.Spec.Credentials
}

func (m *MongoDB) GetSecurity() *Security {
	return m.Spec.GetSecurity()
}

func (m *MongoDB) GetConnectionSpec() *ConnectionSpec {
	return &m.Spec.ConnectionSpec
}

func (m *MongoDB) GetPrometheus() *v1.Prometheus {
	return m.Spec.Prometheus
}

func (m *MongoDB) GetBackupSpec() *Backup {
	return m.Spec.Backup
}

func (m *MongoDB) GetResourceType() ResourceType {
	return m.Spec.ResourceType
}

func (m *MongoDB) IsReplicaSet() bool {
	return m.GetResourceType() == ReplicaSet
}

func (m *MongoDB) IsShardedCluster() bool {
	return m.GetResourceType() == ShardedCluster
}

func (m *MongoDB) GetResourceName() string {
	return m.Name
}

func (m *MongoDB) GetOwnerLabels() map[string]string {
	return map[string]string{
		util.OperatorLabelName: util.OperatorLabelValue,
		LabelResourceOwner:     m.Name,
	}
}

// GetKind returns the Kind of the MongoDB resource. This is needed because
// when objects are retrieved from the Kubernetes API, the TypeMeta
// (which contains Kind and APIVersion) is not populated.
func (m *MongoDB) GetKind() string {
	return "MongoDB"
}

// AgentAPIKeySecretName returns the agent credential Secret name for a project.
func AgentAPIKeySecretName(projectID string) string {
	return fmt.Sprintf("%s-group-secret", projectID)
}

// GetSecretsMountedIntoDBPod includes the resolved project, which may not be in status yet.
func (m *MongoDB) GetSecretsMountedIntoDBPod(projectID string) []string {
	secrets := []string{}
	if projectID != "" {
		secrets = append(secrets, AgentAPIKeySecretName(projectID))
	}
	var tls string
	if m.Spec.ResourceType == ShardedCluster {
		for i := 0; i < m.Spec.ShardCount; i++ {
			tls = m.GetSecurity().MemberCertificateSecretName(m.ShardName(i))
			if tls != "" {
				secrets = append(secrets, tls)
			}
		}
		tls = m.GetSecurity().MemberCertificateSecretName(m.ConfigRsName())
		if tls != "" {
			secrets = append(secrets, tls)
		}
		tls = m.GetSecurity().MemberCertificateSecretName(m.ConfigRsName())
		if tls != "" {
			secrets = append(secrets, tls)
		}
	} else {
		tls = m.GetSecurity().MemberCertificateSecretName(m.Name)
		if tls != "" {
			secrets = append(secrets, tls)
		}
	}
	agentCerts := m.GetSecurity().AgentClientCertificateSecretName(m.Name)
	if agentCerts != "" {
		secrets = append(secrets, agentCerts)
	}
	if m.Spec.Security.Authentication != nil && m.Spec.Security.Authentication.Ldap != nil {
		secrets = append(secrets, m.Spec.GetSecurity().Authentication.Ldap.BindQuerySecretRef.Name)
		if m.Spec.Security.Authentication != nil && m.Spec.Security.Authentication.Agents.AutomationPasswordSecretRef.Name != "" {
			secrets = append(secrets, m.Spec.Security.Authentication.Agents.AutomationPasswordSecretRef.Name)
		}
	}
	return secrets
}

func (m *MongoDB) GetHostNameOverrideConfigmapName() string {
	return fmt.Sprintf("%s-hostname-override", m.Name)
}

func (m *MongoDB) GetReplicaSetName() string {
	if !m.IsReplicaSet() {
		panic(errors.Errorf("ReplicaSetName is only applicable for ReplicaSet topology, but got %s", m.Spec.Topology))
	}
	if m.Spec.ReplicaSetNameOverride != "" {
		return m.Spec.ReplicaSetNameOverride
	}
	return m.GetName()
}

func (m *MongoDB) TelemetryIdentifier() string {
	return string(m.UID)
}

func (m *MongoDB) DeploymentTopology() v1.DeploymentTopology {
	if m.Spec.IsMultiCluster() {
		return v1.DeploymentTopologyMultiCluster
	}
	return v1.DeploymentTopologySingleCluster
}

// OpsManagerDeploymentName is the name Ops Manager resolves this deployment by; standalones match on hostname:
// https://github.com/10gen/ops-manager/blob/main/server/src/main/com/xgen/cloud/monitoring/ingestion/_public/svc/MetricsIngestionSvc.java#L333-L355
func (m *MongoDB) OpsManagerDeploymentName() string {
	switch m.GetResourceType() {
	case ReplicaSet:
		return m.GetReplicaSetName()
	case ShardedCluster:
		return m.GetShardedClusterName()
	case Standalone:
		return m.StandaloneHostname()
	default:
		return ""
	}
}

// StandaloneHostname is the hostname of the standalone's single pod, as registered in the automation config.
func (m *MongoDB) StandaloneHostname() string {
	return dns.GetPodFQDN(dns.GetPodName(m.Name, 0), m.ServiceName(), m.Namespace, m.Spec.GetClusterDomain(), nil)
}

func (m *MongoDB) IsRoleAppDB() bool {
	return m.Spec.Role == RoleAppDB
}

type AdditionalMongodConfigType int

const (
	StandaloneConfig = iota
	ReplicaSetConfig
	MongosConfig
	ConfigServerConfig
	ShardConfig
)

func GetLastAdditionalMongodConfigByType(lastSpec *MongoDbSpec, configType AdditionalMongodConfigType) (*AdditionalMongodConfig, error) {
	if lastSpec == nil {
		return &AdditionalMongodConfig{}, nil
	}

	switch configType {
	case ReplicaSetConfig, StandaloneConfig:
		return lastSpec.GetAdditionalMongodConfig(), nil
	case MongosConfig:
		return lastSpec.MongosSpec.GetAdditionalMongodConfig(), nil
	case ConfigServerConfig:
		return lastSpec.ConfigSrvSpec.GetAdditionalMongodConfig(), nil
	case ShardConfig:
		return lastSpec.ShardSpec.GetAdditionalMongodConfig(), nil
	}
	return &AdditionalMongodConfig{}, nil
}

// GetLastAdditionalMongodConfigByType returns the last successfully achieved AdditionalMongodConfigType for the given component.
func (m *MongoDB) GetLastAdditionalMongodConfigByType(configType AdditionalMongodConfigType) (*AdditionalMongodConfig, error) {
	if m.Spec.GetResourceType() == ReplicaSet {
		panic(errors.Errorf("this method cannot be used from ReplicaSet controller; use non-method GetLastAdditionalMongodConfigByType and pass lastSpec from the deployment state."))
	}
	if m.Spec.GetResourceType() == ShardedCluster {
		panic(errors.Errorf("this method cannot be used from ShardedCluster controller; use non-method GetLastAdditionalMongodConfigByType and pass lastSpec from the deployment state."))
	}
	lastSpec, err := m.GetLastSpec()
	if err != nil || lastSpec == nil {
		return &AdditionalMongodConfig{}, err
	}
	return GetLastAdditionalMongodConfigByType(lastSpec, configType)
}

type ClusterSpecList []ClusterSpecItem

// ClusterSpecItem is the mongodb multi-cluster spec that is specific to a
// particular Kubernetes cluster, this maps to the statefulset created in each cluster
type ClusterSpecItem struct {
	// ClusterName is name of the cluster where the MongoDB Statefulset will be scheduled, the
	// name should have a one on one mapping with the service-account created in the central cluster
	// to talk to the workload clusters.
	ClusterName string `json:"clusterName,omitempty"`
	// this is an optional service, it will get the name "<rsName>-service" in case not provided
	Service string `json:"service,omitempty"`
	// ExternalAccessConfiguration provides external access configuration for Multi-Cluster.
	// +optional
	ExternalAccessConfiguration *ExternalAccessConfiguration `json:"externalAccess,omitempty"`
	// InternalConnectivity customizes this member cluster's per-pod internal Services. The
	// per-member-cluster entries are merged on top of the top-level spec.internalConnectivity
	// (and, on the MongoDB kind, the per-component spec.shard/configSrv/mongos) values (per
	// annotation key, the most specific entry wins). It is honoured by the MongoDB kind's
	// multi-cluster sharded topology and by the MongoDBMultiCluster kind.
	// +optional
	InternalConnectivity *InternalConnectivityConfiguration `json:"internalConnectivity,omitempty"`
	// Amount of members for this MongoDB Replica Set
	Members int `json:"members"`
	// MemberConfig allows to specify votes, priorities and tags for each of the mongodb process.
	// +optional
	MemberConfig []automationconfig.MemberOptions `json:"memberConfig,omitempty"`
	// +optional
	StatefulSetConfiguration *v1.StatefulSetConfiguration `json:"statefulSet,omitempty"`
	// +optional
	PodSpec *MongoDbPodSpec `json:"podSpec,omitempty"`
}

// ClusterSpecItemOverride is almost exact copy of ClusterSpecItem object.
// The object is used in ClusterSpecList in ShardedClusterComponentOverrideSpec in shard overrides.
// The difference lies in some fields being optional, e.g. Members to make it possible to NOT override fields and rely on
// what was set in top level shard configuration.
type ClusterSpecItemOverride struct {
	// ClusterName is name of the cluster where the MongoDB Statefulset will be scheduled, the
	// name should have a one on one mapping with the service-account created in the central cluster
	// to talk to the workload clusters.
	ClusterName string `json:"clusterName,omitempty"`
	// Amount of members for this MongoDB Replica Set
	// +optional
	Members *int `json:"members"`
	// MemberConfig allows to specify votes, priorities and tags for each of the mongodb process.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	MemberConfig []automationconfig.MemberOptions `json:"memberConfig,omitempty"`
	// +optional
	StatefulSetConfiguration *v1.StatefulSetConfiguration `json:"statefulSet,omitempty"`
	// +optional
	PodSpec *MongoDbPodSpec `json:"podSpec,omitempty"`
}

// +kubebuilder:object:generate=false
type DbSpec interface {
	Replicas() int
	GetClusterDomain() string
	GetMongoDBVersion() string
	GetSecurityAuthenticationModes() []string
	GetResourceType() ResourceType
	IsSecurityTLSConfigEnabled() bool
	GetFeatureCompatibilityVersion() *string
	GetHorizonConfig() []MongoDBHorizonConfig
	GetAdditionalMongodConfig() *AdditionalMongodConfig
	GetExternalDomain() *string
	GetMemberOptions() []automationconfig.MemberOptions
	GetAgentConfig() AgentConfig
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type MongoDBList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`
	Items           []MongoDB `json:"items"`
}

type MongoDBHorizonConfig map[string]string

type MongoDBConnectivity struct {
	// ReplicaSetHorizons holds list of maps of horizons to be configured in each of MongoDB processes.
	// Horizons map horizon names to the node addresses for each process in the replicaset, e.g.:
	//  [
	//    {
	//      "internal": "my-rs-0.my-internal-domain.com:31843",
	//      "external": "my-rs-0.my-external-domain.com:21467"
	//    },
	//    {
	//      "internal": "my-rs-1.my-internal-domain.com:31843",
	//      "external": "my-rs-1.my-external-domain.com:21467"
	//    },
	//    ...
	//  ]
	// The key of each item in the map is an arbitrary, user-chosen string that
	// represents the name of the horizon. The value of the item is the host and,
	// optionally, the port that this mongod node will be connected to from.
	// +optional
	ReplicaSetHorizons []MongoDBHorizonConfig `json:"replicaSetHorizons,omitempty"`
}

type MongoDbStatus struct {
	status.Common                          `json:",inline"`
	BackupStatus                           *BackupStatus `json:"backup,omitempty"`
	status.MongodbShardedClusterSizeConfig `json:",inline"`
	SizeStatusInClusters                   *status.MongodbShardedSizeStatusInClusters `json:"sizeStatusInClusters,omitempty"`
	Members                                int                                        `json:"members,omitempty"`
	Version                                string                                     `json:"version"`
	Link                                   string                                     `json:"link,omitempty"`
	ProjectId                              string                                     `json:"projectId,omitempty"`
	FeatureCompatibilityVersion            string                                     `json:"featureCompatibilityVersion,omitempty"`
	Warnings                               []status.Warning                           `json:"warnings,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// CertificateRenewals reports the next automatic renewal of the operator-managed leaf certificates,
	// per category. Set only with spec.security.managedCertificate.
	// +optional
	CertificateRenewals *status.CertificateRenewalStatus `json:"certificateRenewals,omitempty"`
	// MigrationObservedExternalMembersCount is how many spec.externalMembers were observed on the last
	// reconcile while migration is active. The next reconcile compares this to the current external count
	// to detect Pruning. Unset when no externalMembers remain (omitted from serialized status).
	// NOTE: This field is only used for MongoDB CR resources. It is always nil when MongoDbStatus is
	// embedded in OpsManager's AppDbStatus, but appears in the CRD schema due to Go struct embedding.
	// This is accepted technical debt until AppDbStatus is decoupled from MongoDbStatus.
	// +optional
	MigrationObservedExternalMembersCount *int `json:"migrationObservedExternalMembersCount,omitempty"`
}

type BackupMode string

type BackupStatus struct {
	StatusName string `json:"statusName"`
}

type ExternalMember struct {
	// ProcessName contains the name of the external process as it appears in the `processes` field in the AC.
	// +kubebuilder:validation:Required
	ProcessName string `json:"processName"`

	// Hostname contains the hostname and port of the external process, as it appears in the `processes` field in the AC.
	// +kubebuilder:validation:Required
	Hostname string `json:"hostname"`

	// Type specifies the type of the external member, whether it's a mongod or mongos process.
	// This field is not required when the deployment we migrate is a Replica Set since it only contains mongods.
	// However, for a Sharded Cluster deployment, this field is required to distinguish between mongod and mongos processes in the cluster.
	// +kubebuilder:validation:Enum=mongod;mongos
	Type string `json:"type"`

	// ReplicaSetName is required only for mongod processes in a Sharded Cluster deployment
	// It specifies the name of the Replica Set that the mongod process belongs to.
	// This field will help to determine whether the mongod process belongs to the config server or a shard (and in which shard).
	// +optional
	ReplicaSetName string `json:"replicaSetName"`
}

const (
	// ExternalMemberTypeMongod and ExternalMemberTypeMongos are the allowed values of ExternalMember.Type.
	ExternalMemberTypeMongod = "mongod"
	ExternalMemberTypeMongos = "mongos"
)

// +kubebuilder:validation:XValidation:rule="!has(self.role) || self.role != 'AppDB' || !has(self.security) || !has(self.security.authentication) || (self.security.authentication.enabled == true && has(self.security.authentication.modes) && size(self.security.authentication.modes) == 1 && self.security.authentication.modes[0] == 'SCRAM')",message="spec.security.authentication must be enabled with modes [SCRAM] only when spec.role is AppDB, or omitted entirely"
// +kubebuilder:validation:XValidation:rule="!has(self.role) || self.role != 'AppDB' || !has(self.security) || !has(self.security.authentication) || self.security.authentication.ignoreUnknownUsers == true",message="spec.security.authentication.ignoreUnknownUsers must be true when spec.role is AppDB and authentication is set"
// +kubebuilder:validation:XValidation:rule="!has(self.role) || self.role != 'AppDB' || self.type == 'ReplicaSet'",message="spec.resourceType must be ReplicaSet when spec.role is AppDB"
// +kubebuilder:validation:XValidation:rule="has(self.role) == has(oldSelf.role) && (!has(self.role) || self.role == oldSelf.role)",message="spec.role is immutable: it cannot be added, removed, or changed after creation; to stop using a resource as AppDB, perform a reverse migration (delete the resource)"
type DbCommonSpec struct {
	// +kubebuilder:validation:Pattern=^[0-9]+.[0-9]+.[0-9]+(-.+)?$|^$
	// +kubebuilder:validation:Required
	Version                     string      `json:"version"`
	FeatureCompatibilityVersion *string     `json:"featureCompatibilityVersion,omitempty"`
	Agent                       AgentConfig `json:"agent,omitempty"`
	// +kubebuilder:validation:Format="hostname"
	ClusterDomain  string `json:"clusterDomain,omitempty"`
	ConnectionSpec `json:",inline"`

	// +kubebuilder:validation:Enum=DEBUG;INFO;WARN;ERROR;FATAL
	LogLevel LogLevel `json:"logLevel,omitempty"`
	// ExternalAccessConfiguration provides external access configuration.
	// +optional
	ExternalAccessConfiguration *ExternalAccessConfiguration `json:"externalAccess,omitempty"`

	// InternalConnectivity customizes the multi-cluster per-pod internal Services
	// ("<pod>-svc") the operator creates for this resource. Per-component (spec.shard,
	// spec.configSrv, spec.mongos) and per-member-cluster (clusterSpecList[]) entries are merged
	// on top of this one; more specific entries win on annotation key conflicts. On the MongoDB
	// kind it has no effect on single-cluster deployments.
	// +optional
	InternalConnectivity *InternalConnectivityConfiguration `json:"internalConnectivity,omitempty"`

	Persistent *bool `json:"persistent,omitempty"`
	// The type of MongoDB deployment. One of 'ReplicaSet', 'ShardedCluster' and 'Standalone'.
	// Standalone is deprecated and will not be supported in the next major version, migrate to a
	// one member ReplicaSet.
	// +kubebuilder:validation:Enum=Standalone;ReplicaSet;ShardedCluster
	// +kubebuilder:validation:Required
	ResourceType ResourceType `json:"type"`
	// +optional
	Security     *Security            `json:"security,omitempty"`
	Connectivity *MongoDBConnectivity `json:"connectivity,omitempty"`
	Backup       *Backup              `json:"backup,omitempty"`

	// Prometheus configurations.
	// +optional
	Prometheus *v1.Prometheus `json:"prometheus,omitempty"`

	// +optional
	// StatefulSetConfiguration provides the statefulset override for each of the cluster's statefulset
	// if "StatefulSetConfiguration" is specified at cluster level under "clusterSpecList" that takes precedence over
	// the global one
	StatefulSetConfiguration *v1.StatefulSetConfiguration `json:"statefulSet,omitempty"`

	// AdditionalMongodConfig is additional configuration that can be passed to
	// each data-bearing mongod at runtime. Uses the same structure as the mongod
	// configuration file:
	// https://docs.mongodb.com/manual/reference/configuration-options/
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	AdditionalMongodConfig *AdditionalMongodConfig `json:"additionalMongodConfig,omitempty"`

	// In few service mesh options for ex: Istio, by default we would need to duplicate the
	// service objects created per pod in all the clusters to enable DNS resolution. Users can
	// however configure their ServiceMesh with DNS proxy(https://istio.io/latest/docs/ops/configuration/traffic-management/dns-proxy/)
	// enabled in which case the operator doesn't need to create the service objects per cluster. This options tells the operator
	// whether it should create the service objects in all the clusters or not. By default, if not specified the operator would create the duplicate svc objects.
	// +optional
	DuplicateServiceObjects *bool `json:"duplicateServiceObjects,omitempty"`

	// Topology sets the desired cluster topology of MongoDB resources
	// It defaults (if empty or not set) to SingleCluster. If MultiCluster specified,
	// then clusterSpecList field is mandatory and at least one member cluster has to be specified.
	// +kubebuilder:validation:Enum=SingleCluster;MultiCluster
	// +optional
	Topology string `json:"topology,omitempty"`

	// Role marks this resource as playing a special role for another MongoDB
	// Kubernetes resource. Currently only AppDB is supported, marking this
	// resource as the externally-managed Application Database for a
	// MongoDBOpsManager resource.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == '' || self == 'AppDB'",message="spec.role must be 'AppDB' when set"
	Role string `json:"role,omitempty"`

	// DownloadBase is the directory on the MongoDB host where the automation agent
	// downloads and extracts MongoDB binaries. It is always used by the operator, and
	// the keyfile path is derived from it (<downloadBase>/keyfile). If empty, it
	// defaults to "/var/lib/mongodb-mms-automation".
	// This field should only be set (and only if needed) when migrating an existing
	// VM-based deployment to the operator.
	// +optional
	DownloadBase string `json:"downloadBase,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.role) || self.role != 'AppDB' || !has(self.topology) || self.topology != 'MultiCluster'",message="spec.topology MultiCluster is not supported when spec.role is AppDB"
// +kubebuilder:validation:XValidation:rule="!has(self.role) || self.role != 'AppDB' || (has(self.members) && self.members >= 3)",message="spec.members must be >= 3 when spec.role is AppDB"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.externalMembers) || (has(self.externalMembers) ? size(self.externalMembers.filter(m, m.type != 'mongos')) : 0) >= size(oldSelf.externalMembers.filter(m, m.type != 'mongos')) - 1",message="at most one external mongod may be removed per update: remove mongod entries from spec.externalMembers one at a time so the replica set keeps its voting majority"
type MongoDbSpec struct {
	// +kubebuilder:pruning:PreserveUnknownFields
	DbCommonSpec                           `json:",inline"`
	ShardedClusterSpec                     `json:",inline"`
	status.MongodbShardedClusterSizeConfig `json:",inline"`

	// Amount of members for this MongoDB Replica Set
	Members int             `json:"members,omitempty"`
	PodSpec *MongoDbPodSpec `json:"podSpec,omitempty"`

	// DEPRECATED please use `spec.statefulSet.spec.serviceName` to provide a custom service name.
	// this is an optional service, it will get the name "<rsName>-service" in case not provided
	Service string `json:"service,omitempty"`

	// MemberConfig allows to specify votes, priorities and tags for each of the mongodb process.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	MemberConfig []automationconfig.MemberOptions `json:"memberConfig,omitempty"`

	// +optional
	ExternalMembers []ExternalMember `json:"externalMembers,omitempty"`

	// +optional
	ReplicaSetNameOverride string `json:"replicaSetNameOverride,omitempty"`
}

func (m *MongoDbSpec) GetExternalDomain() *string {
	if m.ExternalAccessConfiguration != nil {
		return m.ExternalAccessConfiguration.ExternalDomain
	}
	return nil
}

func (m *MongoDbSpec) GetHorizonConfig() []MongoDBHorizonConfig {
	return m.Connectivity.ReplicaSetHorizons
}

func (m *MongoDbSpec) GetMemberOptions() []automationconfig.MemberOptions {
	return m.MemberConfig
}

func (m *MongoDbSpec) GetExternalMembers() []ExternalMember {
	return m.ExternalMembers
}

func (m *MongoDbSpec) GetExternalMemberProcessNames() []string {
	return externalMemberProcessNames(m.ExternalMembers)
}

// GetExternalMembersForRS filters to mongod members matching the given replicaSetName.
func (m *MongoDbSpec) GetExternalMembersForRS(rsName string) []ExternalMember {
	var members []ExternalMember
	for _, em := range m.ExternalMembers {
		if em.Type == ExternalMemberTypeMongod && em.ReplicaSetName == rsName {
			members = append(members, em)
		}
	}
	return members
}

// GetExternalMemberProcessNamesForRS returns process names for mongod external members in the given replica set.
func (m *MongoDbSpec) GetExternalMemberProcessNamesForRS(rsName string) []string {
	return externalMemberProcessNames(m.GetExternalMembersForRS(rsName))
}

// GetExternalMemberProcessNamesForConfigRS returns process names for external mongod members of the config server.
// Uses the AC replica set name, which may differ from the K8s default when an override is set.
func (m *MongoDB) GetExternalMemberProcessNamesForConfigRS() []string {
	return m.Spec.GetExternalMemberProcessNamesForRS(m.ConfigACRsName())
}

// GetExternalMemberProcessNamesForMongos returns process names for external mongos members.
// Mongos processes carry no replica set name, so filtering is by type rather than by RS name.
func (m *MongoDbSpec) GetExternalMemberProcessNamesForMongos() []string {
	var mongos []ExternalMember
	for _, em := range m.ExternalMembers {
		if em.Type == ExternalMemberTypeMongos {
			mongos = append(mongos, em)
		}
	}
	return externalMemberProcessNames(mongos)
}

// externalMemberProcessNames extracts the ProcessName field from each member.
func externalMemberProcessNames(members []ExternalMember) []string {
	var names []string
	for _, m := range members {
		names = append(names, m.ProcessName)
	}
	return names
}

type SnapshotSchedule struct {
	// Number of hours between snapshots.
	// +kubebuilder:validation:Enum=6;8;12;24
	// +optional
	SnapshotIntervalHours *int `json:"snapshotIntervalHours,omitempty"`

	// Number of days to keep recent snapshots.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=365
	// +optional
	SnapshotRetentionDays *int `json:"snapshotRetentionDays,omitempty"`

	// Number of days to retain daily snapshots. Setting 0 will disable this rule.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=365
	// +optional
	DailySnapshotRetentionDays *int `json:"dailySnapshotRetentionDays"`

	// Number of weeks to retain weekly snapshots. Setting 0 will disable this rule
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=365
	// +optional
	WeeklySnapshotRetentionWeeks *int `json:"weeklySnapshotRetentionWeeks,omitempty"`
	// Number of months to retain weekly snapshots. Setting 0 will disable this rule.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=36
	// +optional
	MonthlySnapshotRetentionMonths *int `json:"monthlySnapshotRetentionMonths,omitempty"`
	// Number of hours in the past for which a point-in-time snapshot can be created.
	// +kubebuilder:validation:Enum=1;2;3;4;5;6;7;15;30;60;90;120;180;360
	// +optional
	PointInTimeWindowHours *int `json:"pointInTimeWindowHours,omitempty"`

	// Hour of the day to schedule snapshots using a 24-hour clock, in UTC.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=23
	// +optional
	ReferenceHourOfDay *int `json:"referenceHourOfDay,omitempty"`

	// Minute of the hour to schedule snapshots, in UTC.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=59
	// +optional
	ReferenceMinuteOfHour *int `json:"referenceMinuteOfHour,omitempty"`

	// Day of the week when Ops Manager takes a full snapshot. This ensures a recent complete backup. Ops Manager sets the default value to SUNDAY.
	// +kubebuilder:validation:Enum=SUNDAY;MONDAY;TUESDAY;WEDNESDAY;THURSDAY;FRIDAY;SATURDAY
	// +optional
	FullIncrementalDayOfWeek *string `json:"fullIncrementalDayOfWeek,omitempty"`

	// +kubebuilder:validation:Enum=15;30;60
	ClusterCheckpointIntervalMin *int `json:"clusterCheckpointIntervalMin,omitempty"`
}

// Backup contains configuration options for configuring
// backup for this MongoDB resource
type Backup struct {
	// +kubebuilder:validation:Enum=enabled;disabled;terminated
	// +optional
	Mode BackupMode `json:"mode"`

	// AutoTerminateOnDeletion indicates if the Operator should stop and terminate the Backup before the cleanup,
	// when the MongoDB CR is deleted
	// +optional
	AutoTerminateOnDeletion bool `json:"autoTerminateOnDeletion,omitempty"`

	// +optional
	SnapshotSchedule *SnapshotSchedule `json:"snapshotSchedule,omitempty"`

	// Encryption settings
	// +optional
	Encryption *Encryption `json:"encryption,omitempty"`

	// Assignment Labels set in the Ops Manager
	// +optional
	AssignmentLabels []string `json:"assignmentLabels,omitempty"`
}

func (b *Backup) IsKmipEnabled() bool {
	if b.Encryption == nil || b.Encryption.Kmip == nil {
		return false
	}
	return true
}

func (b *Backup) GetKmip() *KmipConfig {
	if !b.IsKmipEnabled() {
		return nil
	}
	return b.Encryption.Kmip
}

// Encryption contains encryption settings
type Encryption struct {
	// Kmip corresponds to the KMIP configuration assigned to the Ops Manager Project's configuration.
	// +optional
	Kmip *KmipConfig `json:"kmip,omitempty"`
}

// KmipConfig contains Project-level KMIP configuration
type KmipConfig struct {
	// KMIP Client configuration
	Client v1.KmipClientConfig `json:"client"`
}

type LogRotateForBackupAndMonitoring struct {
	// Maximum size for an individual log file before rotation.
	// OM only supports ints
	SizeThresholdMB int `json:"sizeThresholdMB,omitempty"`
	// Number of hours after which this MongoDB Agent rotates the log file.
	TimeThresholdHrs int `json:"timeThresholdHrs,omitempty"`
}

// AgentLoggingMongodConfig contain settings for the mongodb processes configured by the agent
type AgentLoggingMongodConfig struct {
	// +optional
	// LogRotate configures log rotation for the mongodb processes
	LogRotate *automationconfig.CrdLogRotate `json:"logRotate,omitempty"`

	// LogRotate configures audit log rotation for the mongodb processes
	AuditLogRotate *automationconfig.CrdLogRotate `json:"auditlogRotate,omitempty"`

	// +optional
	// SystemLog configures system log of mongod
	SystemLog *automationconfig.SystemLog `json:"systemLog,omitempty"`
}

func (a *AgentLoggingMongodConfig) HasLoggingConfigured() bool {
	if a.LogRotate != nil || a.AuditLogRotate != nil || a.SystemLog != nil {
		return true
	}
	return false
}

type BackupAgent struct {
	// +optional
	// LogRotate configures log rotation for the BackupAgent processes
	LogRotate *LogRotateForBackupAndMonitoring `json:"logRotate,omitempty"`
}

type MonitoringAgent struct {
	// +optional
	// LogRotate configures log rotation for the BackupAgent processes
	LogRotate *LogRotateForBackupAndMonitoring `json:"logRotate,omitempty"`
}

type AgentConfig struct {
	// +optional
	BackupAgent BackupAgent `json:"backupAgent,omitempty"`
	// +optional
	MonitoringAgent MonitoringAgent `json:"monitoringAgent,omitempty"`
	// +optional
	Mongod AgentLoggingMongodConfig `json:"mongod,omitempty"`
	// +optional
	ReadinessProbe ReadinessProbe `json:"readinessProbe,omitempty"`
	// +optional
	StartupParameters StartupParameters `json:"startupOptions"`
	// +optional
	LogLevel LogLevel `json:"logLevel"`
	// +optional
	MaxLogFileDurationHours int `json:"maxLogFileDurationHours,omitempty"`
	// DEPRECATED please use mongod.logRotate
	// +optional
	LogRotate *automationconfig.CrdLogRotate `json:"logRotate,omitempty"`
	// DEPRECATED please use mongod.systemLog
	// +optional
	SystemLog *automationconfig.SystemLog `json:"systemLog,omitempty"`
}

type MonitoringAgentConfig struct {
	StartupParameters StartupParameters `json:"startupOptions"`
}

type EnvironmentVariables map[string]string

type ReadinessProbe struct {
	EnvironmentVariables `json:"environmentVariables,omitempty"`
}

// StartupParameters can be used to configure the startup parameters with which the agent starts. That also contains
// log rotation settings as defined here:
type StartupParameters map[string]string

func (s StartupParameters) ToCommandLineArgs() string {
	var keys []string
	for k := range s {
		keys = append(keys, k)
	}

	// order must be preserved to ensure the same set of command line arguments
	// results in the same StatefulSet template spec.
	sort.SliceStable(keys, func(i, j int) bool {
		return keys[i] < keys[j]
	})

	sb := strings.Builder{}
	for _, key := range keys {
		if value := s[key]; value != "" {
			sb.Write(fmt.Appendf(nil, " -%s=%s", key, value))
		} else {
			sb.Write(fmt.Appendf(nil, " -%s", key))
		}
	}
	return sb.String()
}

// ToSettingsFile renders native agent settings without interpreting option types.
func (s StartupParameters) ToSettingsFile() (string, error) {
	var content strings.Builder
	for _, key := range slices.Sorted(maps.Keys(s)) {
		if key == "" || strings.TrimSpace(key) != key || strings.HasPrefix(key, "#") || strings.HasPrefix(key, "-") || strings.ContainsAny(key, "=\r\n\x00") {
			return "", fmt.Errorf("invalid agent setting name %q", key)
		}
		value := s[key]
		if util.ContainsLineBreakOrNUL(value) {
			return "", fmt.Errorf("agent setting %q contains a line break or NUL byte", key)
		}
		if strings.TrimSpace(value) != value {
			return "", fmt.Errorf("agent setting %q has leading or trailing whitespace", key)
		}
		content.WriteString(key + "=" + value + "\n")
	}
	return content.String(), nil
}

func (m *MongoDB) DesiredReplicas() int {
	return m.Spec.Members
}

func (m *MongoDB) CurrentReplicas() int {
	return m.Status.Members
}

// GetMongoDBVersion returns the version of the MongoDB.
func (m *MongoDbSpec) GetMongoDBVersion() string {
	return m.Version
}

func (m *MongoDbSpec) GetClusterDomain() string {
	if m.ClusterDomain != "" {
		return m.ClusterDomain
	}
	return "cluster.local"
}

func (m *MongoDbSpec) MinimumMajorVersion() uint64 {
	if m.FeatureCompatibilityVersion != nil && *m.FeatureCompatibilityVersion != "" {
		fcvString := *m.FeatureCompatibilityVersion

		// ignore errors here as the format of FCV/version is handled by CRD validation
		semverFcv, _ := fcv.FeatureCompatibilityVersionToSemverFormat(fcvString)
		return semverFcv.Major
	}
	semverVersion, _ := semver.Make(m.GetMongoDBVersion())
	return semverVersion.Major
}

// ProjectConfig contains the configuration expected from the `project` (ConfigMap) under Data.
type ProjectConfig struct {
	BaseURL     string
	ProjectName string
	OrgID       string
	env.SSLProjectConfig
}

// Credentials contains the configuration expected from the `credentials` (Secret)` attribute in
// `.spec.credentials`.
type Credentials struct {
	// +required
	PublicAPIKey string

	// +required
	PrivateAPIKey string
}

type ConfigMapRef struct {
	Name string `json:"name,omitempty"`
}

type PrivateCloudConfig struct {
	ConfigMapRef ConfigMapRef `json:"configMapRef,omitempty"`
}

// ConnectionSpec holds fields required to establish an Ops Manager connection
// note, that the fields are marked as 'omitempty' as otherwise they are shown for AppDB
// which is not good
type ConnectionSpec struct {
	SharedConnectionSpec `json:",inline"`
	// Name of the Secret holding credentials information
	// +kubebuilder:validation:Required
	Credentials string `json:"credentials"`
}

type SharedConnectionSpec struct {
	// Transient field - the name of the project. By default, is equal to the name of the resource
	// though can be overridden if the ConfigMap specifies a different name
	ProjectName string `json:"-"` // ignore when marshalling

	// Dev note: don't reference these two fields directly - use the `getProject` method instead

	OpsManagerConfig   *PrivateCloudConfig `json:"opsManager,omitempty"`
	CloudManagerConfig *PrivateCloudConfig `json:"cloudManager,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="!(has(self.roles) && has(self.roleRefs)) || !(self.roles.size() > 0 && self.roleRefs.size() > 0)",message="At most one of roles or roleRefs can be non-empty"
// +kubebuilder:validation:XValidation:rule="!(has(self.certsSecretPrefix) && self.certsSecretPrefix.size() > 0 && has(self.managedCertificate))",message="security.certsSecretPrefix and security.managedCertificate are mutually exclusive"
// +kubebuilder:validation:XValidation:rule="!(has(self.tls) && has(self.tls.ca) && self.tls.ca.size() > 0 && has(self.managedCertificate))",message="security.tls.ca and security.managedCertificate are mutually exclusive: with operator-managed certificates the operator supplies the CA bundle."
// security.managedCertificate.subjects is immutable once the managedCertificate block is in place:
// mongod recognises the members of a deployment by the subject of their certificates, and the
// operator replaces the certificates one pod at a time, so a change leaves members carrying the old
// subject and members carrying the new one in the same deployment, and they stop recognising each
// other.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.managedCertificate) || !has(self.managedCertificate) || (has(self.managedCertificate.subjects) == has(oldSelf.managedCertificate.subjects) && (!has(self.managedCertificate.subjects) || self.managedCertificate.subjects == oldSelf.managedCertificate.subjects))",message="security.managedCertificate.subjects field is immutable it cannot change once the managedCertificate block is in place."
type Security struct {
	TLSConfig      *TLSConfig      `json:"tls,omitempty"`
	Authentication *Authentication `json:"authentication,omitempty"`

	// +optional
	Roles []MongoDBRole `json:"roles,omitempty"`

	// +optional
	RoleRefs []MongoDBRoleRef `json:"roleRefs,omitempty"`

	// +optional
	CertificatesSecretsPrefix string `json:"certsSecretPrefix"`

	// ManagedCertificate makes the operator create and own the cert-manager
	// Certificate(s) for every cert a resource needs (member/server TLS, the
	// internal-cluster clusterfile when x509 internal auth is used, and the agent
	// cert), so users do not hand-craft any certificate Secrets. Certificates are
	// grouped into two categories, server (serverAuth) and client (clientAuth).
	// Each signed either by a user-configured issuer (managedCertificate.server
	// or managedCertificate.client) or, when no issuer is given, by an operator-managed
	// self-signed CA. Setting managedCertificate enables TLS on its own
	// (no need to also set security.tls.enabled) and is mutually exclusive with
	// security.certsSecretPrefix.
	// +optional
	ManagedCertificate *ManagedCertificate `json:"managedCertificate,omitempty"`
}

// IsManagedCertificateEnabled reports whether the operator should create and own
// the cert-manager Certificate(s) for this resource's certs (nil-safe). Writing the
// security.managedCertificate block is what turns the feature on, so its presence is enough.
// An issuer is still optional per category, when one is absent the operator signs that
// category's certs with its own self-signed CA, so an empty managedCertificate: {} block is
// valid and the operator uses a self-signed CA for both categories.
func (s *Security) IsManagedCertificateEnabled() bool {
	return s != nil && s.ManagedCertificate != nil
}

// IsMigratingToManagedCertificate reports whether the resource is being moved from legacy way of
// configuring certificates (user created cert secrets provided to CR) to operator-managed certificates.
// lastAchieved is the security of the last spec the operator applied successfully, current is the security in the spec
// now. The last applied spec is only saved when a reconcile succeeds, so this stays true on every
// reconcile until the migration has finished.
//
// A resource that had TLS off is not migrating: it had no certificate files, so turning on
// managedCertificate is the same as turning on TLS.
func IsMigratingToManagedCertificate(lastAchieved, current *Security) bool {
	return lastAchieved.IsTLSEnabled() && !lastAchieved.IsManagedCertificateEnabled() && current.IsManagedCertificateEnabled()
}

// ManagedCertificateCARefs returns every CA input of the operator-managed certificates, the `ca` and the
// additionalTrustedCAs of both the server and the client category. Changes to these ConfigMaps/Secrets
// rebuild the CA trust bundles, so the operator watches them.
func (s *Security) ManagedCertificateCARefs() []CARef {
	if !s.IsManagedCertificateEnabled() {
		return nil
	}
	var refs []CARef
	for _, cfg := range []*CertificateConfig{s.ManagedCertificate.Server, s.ManagedCertificate.Client} {
		if cfg == nil {
			continue
		}
		if cfg.CA != nil {
			refs = append(refs, *cfg.CA)
		}
		refs = append(refs, cfg.AdditionalTrustedCAs...)
	}
	return refs
}

// MemberCertificateSecretName returns the name of the secret containing the member TLS certs.
func (s *Security) MemberCertificateSecretName(defaultName string) string {
	if s.CertificatesSecretsPrefix != "" {
		return fmt.Sprintf("%s-%s-cert", s.CertificatesSecretsPrefix, defaultName)
	}
	if s.IsManagedCertificateEnabled() {
		return fmt.Sprintf("%s-managed-cert", defaultName)
	}

	// The default behaviour is to use the `defaultname-cert` format
	return fmt.Sprintf("%s-cert", defaultName)
}

func (d *DbCommonSpec) IsAgentImageOverridden() bool {
	if d.StatefulSetConfiguration != nil && isAgentImageOverriden(d.StatefulSetConfiguration.SpecWrapper.Spec.Template.Spec.Containers) {
		return true
	}

	return false
}

func (d *DbCommonSpec) GetSecurity() *Security {
	if d.Security == nil {
		return &Security{}
	}
	return d.Security
}

func (d *DbCommonSpec) GetExternalDomain() *string {
	if d.ExternalAccessConfiguration != nil {
		return d.ExternalAccessConfiguration.ExternalDomain
	}
	return nil
}

func (d *DbCommonSpec) GetAgentConfig() AgentConfig {
	return d.Agent
}

func (d *DbCommonSpec) GetAdditionalMongodConfig() *AdditionalMongodConfig {
	if d == nil || d.AdditionalMongodConfig == nil {
		return &AdditionalMongodConfig{}
	}

	return d.AdditionalMongodConfig
}

// GetInternalConnectivityAnnotations returns the top-level internal connectivity annotations, or nil.
func (d *DbCommonSpec) GetInternalConnectivityAnnotations() map[string]string {
	if d.InternalConnectivity == nil {
		return nil
	}
	return d.InternalConnectivity.Annotations
}

func (d *DbCommonSpec) GetRole() string {
	return d.Role
}

func (d *DbCommonSpec) GetDownloadBase() string {
	if d.DownloadBase != "" {
		return d.DownloadBase
	}
	return util.DefaultPvcMmsMountPath
}

// GetExternalMembersHostnames returns the hostname list (host:port) the
// caller should embed in this MongoDB resource's connection string:
func (m *MongoDB) GetExternalMembersHostnames() []string {
	var hostnames []string

	// External members, filtered by Type.
	var allowed func(em ExternalMember) bool
	switch m.Spec.ResourceType {
	case ReplicaSet:
		allowed = func(em ExternalMember) bool { return em.Type == "" || em.Type == ExternalMemberTypeMongod }
	case ShardedCluster:
		allowed = func(em ExternalMember) bool { return em.Type == ExternalMemberTypeMongos }
	}
	if allowed != nil {
		for _, em := range m.Spec.ExternalMembers {
			if allowed(em) {
				hostnames = append(hostnames, em.Hostname)
			}
		}
	}

	return hostnames
}

// GetRSHostnamesAndPorts returns all hostnames and ports for each member of the replicaset, not including external members
// This function is only used for replica sets.
// It can't be used for sharded clusters due to dependencies on the cluster mapping. Use the reconciler helper object in that case.
func (m *MongoDB) GetRSHostnamesAndPorts() []string {
	if !m.IsReplicaSet() {
		return nil
	}
	hostnames, _ := dns.GetDNSNames(m.Name, m.ServiceName(), m.Namespace, m.Spec.GetClusterDomain(), scale.ReplicasThisReconciliation(m), m.Spec.DbCommonSpec.GetExternalDomain())
	portOrDefault := m.Spec.GetAdditionalMongodConfig().GetPortOrDefault()

	hostnamePorts := make([]string, len(hostnames))
	for idx, hostname := range hostnames {
		hostnamePorts[idx] = fmt.Sprintf("%s:%d", hostname, portOrDefault)
	}
	return hostnamePorts
}

func (s *Security) GetTLSCAFilePath(defaultPath string) string {
	if s == nil || s.TLSConfig == nil {
		return defaultPath
	}
	return s.TLSConfig.GetCAFilePath(defaultPath)
}

func (s *Security) IsTLSEnabled() bool {
	if s == nil {
		return false
	}
	if s.TLSConfig != nil {
		if s.TLSConfig.Enabled {
			return true
		}
	}
	// managedCertificate provisions TLS certs, so enabling it enables TLS on its own.
	// It is mutually exclusive with certsSecretPrefix, so it is the only non-deprecated
	// TLS-on signal a managed user has (they cannot rely on the deprecated tls.enabled
	// field).
	if s.IsManagedCertificateEnabled() {
		return true
	}
	return s.CertificatesSecretsPrefix != ""
}

// GetAgentMechanism returns the authentication mechanism that the agents will be using.
// The agents will use X509 if it is the only mechanism specified, otherwise they will use SCRAM if specified
// and no auth if no mechanisms exist.
func (s *Security) GetAgentMechanism(currentMechanism string) string {
	if s == nil || s.Authentication == nil {
		return ""
	}
	auth := s.Authentication
	if !s.Authentication.Enabled {
		return ""
	}

	if currentMechanism == "MONGODB-X509" {
		return util.X509
	}

	// If we arrive here, this should
	//  ALWAYS be true, as we do not allow
	// agents.mode to be empty
	// if more than one mode in specified in
	// spec.authentication.modes
	// The check is done in the validation webhook
	if len(s.Authentication.Modes) == 1 {
		return string(s.Authentication.Modes[0])
	}
	return auth.Agents.Mode
}

// ShouldUseX509 determines if the deployment should have X509 authentication configured
// whether it was configured explicitly or if it required as it would be performing
// an illegal transition otherwise.
func (s *Security) ShouldUseX509(currentAgentAuthMode string) bool {
	return s.GetAgentMechanism(currentAgentAuthMode) == util.X509
}

// AgentClientCertificateSecretName returns the name of the Secret that holds the agent
// client TLS certificates.
// If no custom name has been defined, it returns the default one.
func (s Security) AgentClientCertificateSecretName(resourceName string) string {
	secretName := util.AgentSecretName

	if s.CertificatesSecretsPrefix != "" {
		secretName = fmt.Sprintf("%s-%s-%s", s.CertificatesSecretsPrefix, resourceName, util.AgentSecretName)
	} else if s.IsManagedCertificateEnabled() {
		// In managed-certificate mode there is no certsSecretPrefix (the two are mutually
		// exclusive), yet the operator owns the agent Certificate/secret. Use a managed-only name
		// so it can't collide with a shared "agent-certs" secret.
		secretName = fmt.Sprintf("%s-managed-%s", resourceName, util.AgentSecretName)
	}
	if s.ShouldUseClientCertificates() {
		secretName = s.Authentication.Agents.ClientCertificateSecretRefWrap.ClientCertificateSecretRef.Name
	}

	return secretName
}

// The customer has set ClientCertificateSecretRef. This signals that client certs are required,
// even when no x509 agent-auth has been enabled.
func (s Security) ShouldUseClientCertificates() bool {
	return s.Authentication != nil && s.Authentication.Agents.ClientCertificateSecretRefWrap.ClientCertificateSecretRef.Name != ""
}

// GetAgentAutoPEMKeyFilePath returns security.authentication.agents.autoPEMKeyFilePath when set (trimmed).
func (s *Security) GetAgentAutoPEMKeyFilePath() string {
	if s == nil || s.Authentication == nil {
		return ""
	}
	return strings.TrimSpace(s.Authentication.Agents.AutoPEMKeyFilePath)
}

func (s Security) InternalClusterAuthSecretName(defaultName string) string {
	if s.CertificatesSecretsPrefix != "" {
		return fmt.Sprintf("%s-%s-clusterfile", s.CertificatesSecretsPrefix, defaultName)
	}
	if s.IsManagedCertificateEnabled() {
		return fmt.Sprintf("%s-managed-clusterfile", defaultName)
	}
	return fmt.Sprintf("%s-clusterfile", defaultName)
}

// RequiresClientTLSAuthentication checks if client TLS authentication is required, depending
// on a set of defined attributes in the MongoDB resource. This can be explicitly set, setting
// `Authentication.RequiresClientTLSAuthentication` to true or implicitly by setting x509 auth
// as the only auth mechanism.
func (s Security) RequiresClientTLSAuthentication() bool {
	if s.Authentication == nil {
		return false
	}

	if len(s.Authentication.Modes) == 1 && s.Authentication.IsX509Enabled() {
		return true
	}

	return s.Authentication.RequiresClientTLSAuthentication
}

func (s *Security) ShouldUseLDAP(currentAgentAuthMode string) bool {
	return s.GetAgentMechanism(currentAgentAuthMode) == util.LDAP
}

func (s *Security) GetInternalClusterAuthenticationMode() string {
	if s == nil || s.Authentication == nil {
		return ""
	}
	if s.Authentication.InternalCluster != "" {
		return strings.ToUpper(s.Authentication.InternalCluster)
	}
	return ""
}

func (s *Security) RequiresX509ClientCerts() bool {
	return s.GetInternalClusterAuthenticationMode() == util.X509 || s.GetAgentMechanism("") == util.X509
}

// Authentication holds various authentication related settings that affect
// this MongoDB resource.
type Authentication struct {
	Enabled         bool       `json:"enabled"`
	Modes           []AuthMode `json:"modes,omitempty"`
	InternalCluster string     `json:"internalCluster,omitempty"`
	// IgnoreUnknownUsers maps to the inverse of auth.authoritativeSet
	IgnoreUnknownUsers bool `json:"ignoreUnknownUsers,omitempty"`

	// LDAP Configuration
	// +optional
	Ldap *Ldap `json:"ldap,omitempty"`

	// Configuration for OIDC providers
	// +optional
	OIDCProviderConfigs []OIDCProviderConfig `json:"oidcProviderConfigs,omitempty"`

	// Agents contains authentication configuration properties for the agents
	// +optional
	Agents AgentAuthentication `json:"agents,omitempty"`

	// Clients should present valid TLS certificates
	RequiresClientTLSAuthentication bool `json:"requireClientTLSAuthentication,omitempty"`
}

// +kubebuilder:validation:Enum=X509;SCRAM;SCRAM-SHA-1;MONGODB-CR;SCRAM-SHA-256;LDAP;OIDC
type AuthMode string

func ConvertAuthModesToStrings(authModes []AuthMode) []string {
	stringAuth := make([]string, len(authModes))
	for i, auth := range authModes {
		stringAuth[i] = string(auth)
	}
	return stringAuth
}

func IsAuthPresent(authModes []AuthMode, auth string) bool {
	for _, authMode := range authModes {
		if string(authMode) == auth {
			return true
		}
	}
	return false
}

type AuthenticationRestriction struct {
	ClientSource  []string `json:"clientSource,omitempty"`
	ServerAddress []string `json:"serverAddress,omitempty"`
}

type Resource struct {
	// +optional
	Db *string `json:"db,omitempty"`
	// +optional
	Collection *string `json:"collection,omitempty"`
	Cluster    *bool   `json:"cluster,omitempty"`
}

type Privilege struct {
	Actions  []string `json:"actions"`
	Resource Resource `json:"resource"`
}

type InheritedRole struct {
	Db   string `json:"db"`
	Role string `json:"role"`
}

type MongoDBRoleRef struct {
	// +kubebuilder:validation:Required
	Name string `json:"name"`

	// +kubebuilder:validation:Enum=ClusterMongoDBRole
	// +kubebuilder:validation:Required
	Kind string `json:"kind"`
}

type MongoDBRole struct {
	Role                       string                      `json:"role"`
	AuthenticationRestrictions []AuthenticationRestriction `json:"authenticationRestrictions,omitempty"`
	Db                         string                      `json:"db"`
	// +optional
	Privileges []Privilege     `json:"privileges"`
	Roles      []InheritedRole `json:"roles,omitempty"`
}

type AgentAuthentication struct {
	// Mode is the desired Authentication mode that the agents will use
	Mode string `json:"mode"`
	// AutoPEMKeyFilePath is the absolute path to the automation agent’s combined PEM (cert+key) inside
	// database pods (replica set, sharded cluster, standalone, and multi-cluster). When set, the operator configures Ops Manager tls.autoPEMKeyFilePath to this value
	// and mounts the clientCertificateSecretRef PEM at this path (for example when migrating from VMs
	// that already use a non-default path). When empty, the operator uses AgentCertMountPath with the
	// hash derived from the TLS secret. Requires clientCertificateSecretRef when non-empty.
	// This field is meant to be used only in the context of a migration into MCK where the existing project is already configured with a non-default path for the PEM file.
	// In all other cases, this field should be left empty and the operator will use the default path.
	// This field will not be used for MongoDBMultiCluster, AppDB or MongoDB standalone resource.
	// +optional
	AutoPEMKeyFilePath string `json:"autoPEMKeyFilePath,omitempty"`
	// +optional
	AutomationUserName string `json:"automationUserName"`
	// +optional
	AutomationPasswordSecretRef corev1.SecretKeySelector `json:"automationPasswordSecretRef"`
	// +optional
	AutomationLdapGroupDN string `json:"automationLdapGroupDN"`
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	ClientCertificateSecretRefWrap v1.ClientCertificateSecretRefWrapper `json:"clientCertificateSecretRef,omitempty"`
}

// IsX509Enabled determines if X509 is to be enabled at the project level
// it does not necessarily mean that the agents are using X509 authentication
func (a *Authentication) IsX509Enabled() bool {
	if a == nil || !a.Enabled {
		return false
	}

	return stringutil.Contains(a.GetModes(), util.X509)
}

// IsLDAPEnabled determines if LDAP is to be enabled at the project level
func (a *Authentication) IsLDAPEnabled() bool {
	if a == nil || !a.Enabled {
		return false
	}

	return stringutil.Contains(a.GetModes(), util.LDAP)
}

// IsOIDCEnabled determines if OIDC is to be enabled at the project level
func (a *Authentication) IsOIDCEnabled() bool {
	if a == nil || !a.Enabled {
		return false
	}

	return stringutil.Contains(a.GetModes(), util.OIDC)
}

// GetModes returns the modes of the Authentication instance, or an empty
// list if it is nil
func (a *Authentication) GetModes() []string {
	if a == nil {
		return []string{}
	}
	return ConvertAuthModesToStrings(a.Modes)
}

type Ldap struct {
	// +optional
	Servers []string `json:"servers"`

	// +kubebuilder:validation:Enum=tls;none
	// +optional
	TransportSecurity *TransportSecurity `json:"transportSecurity"`
	// +optional
	ValidateLDAPServerConfig *bool `json:"validateLDAPServerConfig"`

	// Allows to point at a ConfigMap/key with a CA file to mount on the Pod
	CAConfigMapRef *corev1.ConfigMapKeySelector `json:"caConfigMapRef,omitempty"`

	// +optional
	BindQueryUser string `json:"bindQueryUser"`
	// +optional
	BindQuerySecretRef SecretRef `json:"bindQueryPasswordSecretRef"`
	// +optional
	AuthzQueryTemplate string `json:"authzQueryTemplate"`
	// +optional
	UserToDNMapping string `json:"userToDNMapping"`
	// +optional
	TimeoutMS int `json:"timeoutMS"`
	// +optional
	UserCacheInvalidationInterval int `json:"userCacheInvalidationInterval"`
}

type OIDCProviderConfig struct {
	// Unique label that identifies this configuration. It is case-sensitive and can only contain the following characters:
	//  - alphanumeric characters (combination of a to z and 0 to 9)
	//  - hyphens (-)
	//  - underscores (_)
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9-_]+$"
	// +kubebuilder:validation:Required
	ConfigurationName string `json:"configurationName"`

	// Issuer value provided by your registered IdP application. Using this URI, MongoDB finds an OpenID Connect Provider
	// Configuration Document, which should be available in the /.wellknown/open-id-configuration endpoint.
	// For MongoDB 8.0+, the combination of issuerURI and audience must be unique across OIDC provider configurations.
	// For other MongoDB versions, the issuerURI itself must be unique.
	// +kubebuilder:validation:Required
	IssuerURI string `json:"issuerURI"`

	// Entity that your external identity provider intends the token for.
	// Enter the audience value from the app you registered with external Identity Provider.
	// +kubebuilder:validation:Required
	Audience string `json:"audience"`

	// Select GroupMembership to grant authorization based on IdP user group membership, or select UserID to grant
	// an individual user authorization.
	// +kubebuilder:validation:Required
	AuthorizationType OIDCAuthorizationType `json:"authorizationType"`

	// The identifier of the claim that includes the user principal identity.
	// Accept the default value unless your IdP uses a different claim.
	// +kubebuilder:default=sub
	// +kubebuilder:validation:Required
	UserClaim string `json:"userClaim"`

	// The identifier of the claim that includes the principal's IdP user group membership information.
	// Required when selected GroupMembership as the authorization type, ignored otherwise
	// +kubebuilder:validation:Optional
	GroupsClaim *string `json:"groupsClaim"`

	// Configure single-sign-on for human user access to deployments with Workforce Identity Federation.
	// For programmatic, application access to deployments use Workload Identity Federation.
	// Only one Workforce Identity Federation IdP can be configured per MongoDB resource
	// +kubebuilder:validation:Required
	AuthorizationMethod OIDCAuthorizationMethod `json:"authorizationMethod"`

	// Unique identifier for your registered application. Enter the clientId value from the app you
	// registered with an external Identity Provider.
	// Required when selected Workforce Identity Federation authorization method
	// +kubebuilder:validation:Optional
	ClientId *string `json:"clientId"`

	// Tokens that give users permission to request data from the authorization endpoint.
	// Only used for Workforce Identity Federation authorization method
	// +kubebuilder:validation:Optional
	RequestedScopes []string `json:"requestedScopes,omitempty"`
}

// +kubebuilder:validation:Enum=GroupMembership;UserID
type OIDCAuthorizationType string

// +kubebuilder:validation:Enum=WorkforceIdentityFederation;WorkloadIdentityFederation
type OIDCAuthorizationMethod string

type SecretRef struct {
	// +kubebuilder:validation:Required
	Name string `json:"name"`
}

type TLSConfig struct {
	// DEPRECATED please enable TLS by setting `security.certsSecretPrefix` or `security.tls.secretRef.prefix`.
	// Enables TLS for this resource. This will make the operator try to mount a
	// Secret with a defined name (<resource-name>-cert).
	// This is only used when enabling TLS on a MongoDB resource, and not on the
	// AppDB, where TLS is configured by setting `secretRef.Name`.
	Enabled bool `json:"enabled,omitempty"`

	AdditionalCertificateDomains []string `json:"additionalCertificateDomains,omitempty"`

	// CA corresponds to a ConfigMap containing the CA certificate used to validate
	// the certificates created already. The ConfigMap must contain a key named ca-pem
	// whose value is the PEM-encoded CA bundle.
	CA string `json:"ca,omitempty"`

	// +optional
	// +kubebuilder:validation:Pattern=`^/[a-zA-Z0-9._\-]+(/[a-zA-Z0-9._\-]+)+$`
	// CAFilePath is the absolute path for the CA certificate file. It must have
	// at least two segments, for example /var/lib/ca/ca-pem. The ConfigMap
	// referenced by tls.CA must contain a key named ca-pem, which the operator
	// projects to this path. If the parent directory overlaps a volume mount
	// declared in your podTemplate, the operator's mount will shadow that mount.
	// Not supported for the AppDB.
	// Default: /mongodb-automation/tls/ca/ca-pem
	CAFilePath string `json:"caFilePath,omitempty"`
}

func (t *TLSConfig) GetCAFilePath(defaultPath string) string {
	if t == nil || t.CAFilePath == "" {
		return defaultPath
	}
	return t.CAFilePath
}

// ManagedCertificate configures operator-managed TLS certificates via cert-manager. Writing this
// block turns the feature on, the operator creates and owns the cert-manager Certificates and
// computes their SANs, secret names and usages. An empty block means the operator signs both
// categories of certs with its own self-signed CAs. Mutually exclusive with
// security.certsSecretPrefix.
type ManagedCertificate struct {
	// Server configures signing and trust for the serverAuth certificates.
	// Omit the block, or omit its issuerRef, to have the operator sign the server
	// certs with its own self-signed CA.
	// +optional
	Server *CertificateConfig `json:"server,omitempty"`

	// Client configures signing and trust for the clientAuth certificates. Omit the
	// block, or omit its issuerRef, to have the operator sign the client certs with
	// its own self-signed CA. When you do set client.issuerRef, the issuer must be
	// able to issue certificates with the clientAuth EKU; if it does
	// not emit its CA in the issued secret's ca.crt, supply that CA via client.ca.
	// +optional
	Client *CertificateConfig `json:"client,omitempty"`

	// Subjects overrides the operator-computed X509 subjects. It is configurable by
	// certificate identity (not by server/client category) because even diff category
	// of certs can have same membership. For example the member (server) cert and
	// clusterFile (client) cert should hold the same subject so that it can be treated
	// as peer.
	// +optional
	Subjects *CertSubjects `json:"subjects,omitempty"`
}

// CertificateConfig configures one certificate category (server or client): who
// signs it, its CA trust input, extra trusted CAs, and the leaf certs renewal cadence.
// +kubebuilder:validation:XValidation:rule="!has(self.ca) || (has(self.issuerRef) && size(self.issuerRef.name) > 0)",message="security.managedCertificate.*.ca is only used with issuerRef, it supplies the CA trust bundle when the issuer does not emit its CA in the issued secret's ca.crt. Set issuerRef, or remove ca"
type CertificateConfig struct {
	// IssuerRef is the cert-manager Issuer/ClusterIssuer that signs a category's
	// certs. Omit to have the operator provision a self-signed CA and sign a
	// category (client or server) certs itself.
	// +optional
	IssuerRef *IssuerRef `json:"issuerRef,omitempty"`

	// CA supplies a category's (client/server) CA trust bundle, used only when issuerRef
	// is set but the issuer does not emit its CA in the issued secret's ca.crt (e.g. a public/ACME
	// server issuer).
	// +optional
	CA *CARef `json:"ca,omitempty"`

	// AdditionalTrustedCAs adds extra CA certificates to a category's trust bundle
	// (server certs are validated against one bundle, client certs against the other).
	// The operator issues no certs from these; used to trust extra client/application
	// CAs and to widen trust during a CA rotation.
	// +optional
	AdditionalTrustedCAs []CARef `json:"additionalTrustedCAs,omitempty"`

	// Duration is the requested lifetime of a category's leaf certificates (not the
	// CA). When unset, defaults to 90 days.
	// +optional
	Duration *metav1.Duration `json:"duration,omitempty"`

	// RenewBefore is how long before expiry cert-manager renews a category's leaf
	// certificates. When unset, defaults to 1/3 of duration.
	// +optional
	RenewBefore *metav1.Duration `json:"renewBefore,omitempty"`
}

// CertSubjects overrides the operator-computed X509 subjects. Any unset subject (or unset
// field within one) falls back to an operator-computed default.
type CertSubjects struct {
	// Membership is the shared subject of the member (server) certificate in every
	// internal authentication mode, and of the internal-cluster clusterfile cert when
	// internal auth is x509. A single field so the two always match, mongod recognizes
	// cluster peers by comparing subject O/OU.
	// +optional
	Membership *X509Subject `json:"membership,omitempty"`

	// Agent is the automation agent cert's subject. It must differ from Membership in
	// at least one of organizations/organizationalUnits attributes, or mongod treats the
	// agent as a cluster peer and auth breaks. The operator registers the $external user
	// from the issued cert's actual subject.
	// +optional
	Agent *X509Subject `json:"agent,omitempty"`
}

// X509Subject is a configurable X509 Distinguished Name. All fields are optional; unset
// fields fall back to operator-computed defaults. CommonName is accepted for issuer
// DN-policy compliance but is not used for hostname verification.
type X509Subject struct {
	// +optional
	Organizations []string `json:"organizations,omitempty"`
	// +optional
	OrganizationalUnits []string `json:"organizationalUnits,omitempty"`
	// +optional
	Countries []string `json:"countries,omitempty"`
	// +optional
	Localities []string `json:"localities,omitempty"`
	// +optional
	Provinces []string `json:"provinces,omitempty"`
	// +optional
	CommonName string `json:"commonName,omitempty"`
}

type CARef struct {
	// Name of the ConfigMap or Secret holding the CA certificate.
	Name string `json:"name"`

	// Kind is the source object type.
	// +kubebuilder:validation:Enum=ConfigMap;Secret
	Kind string `json:"kind"`

	// Key within the ConfigMap/Secret holding the PEM CA certificate — e.g.
	// tls.crt for a cert-manager CA issuer's backing Secret, or ca.crt.
	Key string `json:"key"`
}

// IssuerRef references a cert-manager issuer.
type IssuerRef struct {
	// Name of the issuer.
	Name string `json:"name"`

	// Kind of the issuer, either Issuer (namespaced) or ClusterIssuer.
	// Defaults to Issuer.
	// +kubebuilder:validation:Enum=Issuer;ClusterIssuer
	// +kubebuilder:default=Issuer
	// +optional
	Kind string `json:"kind,omitempty"`
}

func (m *MongoDbSpec) GetTLSConfig() *TLSConfig {
	if m.Security == nil || m.Security.TLSConfig == nil {
		return &TLSConfig{}
	}

	return m.Security.TLSConfig
}

// UnmarshalJSON when unmarshalling a MongoDB instance, we don't want to have any nil references
// these are replaced with an empty instance to prevent nil references by calling InitDefaults
func (m *MongoDB) UnmarshalJSON(data []byte) error {
	type MongoDBJSON *MongoDB
	if err := json.Unmarshal(data, (MongoDBJSON)(m)); err != nil {
		return err
	}

	m.InitDefaults()

	return nil
}

// GetLastSpec returns the last spec that has successfully be applied.
func (m *MongoDB) GetLastSpec() (*MongoDbSpec, error) {
	lastSpecStr := annotations.GetAnnotation(m, util.LastAchievedSpec)
	if lastSpecStr == "" {
		return nil, nil
	}

	lastSpec := MongoDbSpec{}
	if err := json.Unmarshal([]byte(lastSpecStr), &lastSpec); err != nil {
		return nil, err
	}

	return &lastSpec, nil
}

func (m *MongoDB) GetLastConfiguredRoles() ([]string, error) {
	lastRolesStr := annotations.GetAnnotation(m, util.LastConfiguredRoles)
	if lastRolesStr == "" {
		return nil, nil
	}

	lastRoles := []string{}
	if err := json.Unmarshal([]byte(lastRolesStr), &lastRoles); err != nil {
		return nil, err
	}

	return lastRoles, nil
}

func (m *MongoDB) ServiceName() string {
	if m.Spec.StatefulSetConfiguration != nil {
		svc := m.Spec.StatefulSetConfiguration.SpecWrapper.Spec.ServiceName

		if svc != "" {
			return svc
		}
	}

	if m.Spec.Service == "" {
		return dns.GetServiceName(m.GetName())
	}
	return m.Spec.Service
}

func (m *MongoDB) ConfigSrvServiceName() string {
	return m.Name + "-cs"
}

func (m *MongoDB) ShardServiceName() string {
	return m.Name + "-sh"
}

func (m *MongoDB) MongosRsName() string {
	return m.Name + "-mongos"
}

func (m *MongoDB) GetShardedClusterName() string {
	if m.Spec.ShardedClusterNameOverride != "" {
		return m.Spec.ShardedClusterNameOverride
	}
	return m.Name
}

func (m *MongoDB) ConfigRsName() string {
	return m.Name + "-config"
}

func (m *MongoDB) ConfigACRsName() string {
	if m.Spec.ConfigServerNameOverride != "" {
		return m.Spec.ConfigServerNameOverride
	}
	return m.ConfigRsName()
}

// ShardName returns the operator-generated Kubernetes StatefulSet name for shard i (e.g. "my-mdb-0").
// It is the K8s resource name and is never affected by shardNameOverrides. For the Automation Config
// replica set name use ShardACRsName.
func (m *MongoDB) ShardName(i int) string {
	// Unfortunately the pattern used by OM (name_idx) doesn't work as Kubernetes doesn't create the stateful set with an
	// exception: "a DNS-1123 subdomain must consist of lower case alphanumeric characters, '-' or '.'"
	return fmt.Sprintf("%s-%d", m.Name, i)
}

// ShardNameOverrideForShard returns the override entry matching shard i by K8s StatefulSet name, or nil.
func (m *MongoDB) ShardNameOverrideForShard(i int) *ShardNameOverride {
	k8sName := m.ShardName(i)
	for j := range m.Spec.ShardNameOverrides {
		if m.Spec.ShardNameOverrides[j].ShardName == k8sName {
			return &m.Spec.ShardNameOverrides[j]
		}
	}
	return nil
}

// ShardACRsName returns the AC replicaSetName for shard i. Falls back to the K8s default for brevity-form or missing entries.
func (m *MongoDB) ShardACRsName(i int) string {
	if o := m.ShardNameOverrideForShard(i); o != nil && o.ReplicaSetName != "" {
		return o.ReplicaSetName
	}
	return m.ShardName(i)
}

// ShardACRsNames returns the AC replicaSetName of every shard, indexed by shard index.
func (m *MongoDB) ShardACRsNames() []string {
	names := make([]string, m.Spec.ShardCount)
	for i := range names {
		names[i] = m.ShardACRsName(i)
	}
	return names
}

// ShardACShardId returns the AC shard _id for shard i. Falls back to the K8s default for brevity-form or missing entries.
func (m *MongoDB) ShardACShardId(i int) string {
	if o := m.ShardNameOverrideForShard(i); o != nil && o.ShardId != "" {
		return o.ShardId
	}
	return m.ShardName(i)
}

func (m *MongoDB) MultiShardRsName(clusterIdx int, shardIdx int) string {
	return fmt.Sprintf("%s-%d-%d", m.Name, shardIdx, clusterIdx)
}

func (m *MongoDB) MultiMongosRsName(clusterIdx int) string {
	return fmt.Sprintf("%s-mongos-%d", m.Name, clusterIdx)
}

func (m *MongoDB) MultiConfigRsName(clusterIdx int) string {
	return fmt.Sprintf("%s-config-%d", m.Name, clusterIdx)
}

func (m *MongoDB) IsLDAPEnabled() bool {
	if m.Spec.Security == nil || m.Spec.Security.Authentication == nil {
		return false
	}
	return m.Spec.Security.Authentication.IsLDAPEnabled()
}

func (m *MongoDB) IsOIDCEnabled() bool {
	if m.Spec.Security == nil || m.Spec.Security.Authentication == nil {
		return false
	}
	return m.Spec.Security.Authentication.IsOIDCEnabled()
}

// IsMigrationDryRun returns true if the migration dry-run annotation is enabled on the resource.
// In dry-run mode the operator runs a connectivity validation Job instead of performing the
// normal reconciliation.
func (m *MongoDB) IsMigrationDryRun() bool {
	enabled, _ := strconv.ParseBool(m.GetAnnotations()[util.MigrationDryRunAnnotation])
	return enabled
}

func (m *MongoDB) applyComputedReplicaSetMigrationStatus(phase status.Phase, priorStatusMembers int) {
	extCount := len(m.Spec.GetExternalMembers())

	if extCount == 0 {
		// An empty spec.externalMembers only means the user asked for the last VM to go, not that it
		// is gone: until this reconcile succeeds the operator is still removing those processes from
		// the automation config. Leave the migration status untouched so we neither announce
		// MigrationComplete early nor recompute a reason from a spec that no longer has anything to
		// compare against.
		if phase != status.PhaseRunning {
			return
		}
		meta.RemoveStatusCondition(&m.Status.Conditions, status.ConditionNetworkConnectivityVerified)
		m.Status.MigrationObservedExternalMembersCount = nil
		// Only flip Migrating to False if migration was previously active.
		if cond := meta.FindStatusCondition(m.Status.Conditions, status.ConditionMigrating); cond != nil && cond.Status == metav1.ConditionTrue {
			meta.SetStatusCondition(&m.Status.Conditions, status.MigratingCondition(false, ""))
		}
		return
	}

	isDryRun := m.IsMigrationDryRun()
	desiredK8sMembers := m.Spec.Members

	migratingReason := status.ComputeMigratingConditionReason(isDryRun, extCount, m.Status.MigrationObservedExternalMembersCount, desiredK8sMembers, priorStatusMembers)

	meta.SetStatusCondition(&m.Status.Conditions, status.MigratingCondition(true, migratingReason))
}

// sumClusterCounts totals a per-member-cluster count map.
func sumClusterCounts(m map[string]int) int {
	total := 0
	for _, v := range m {
		total += v
	}
	return total
}

// shardedClusterInClusterMemberCount totals the in-Kubernetes mongod/mongos processes described by a
// reconciled sharded size breakdown. It is override-aware
func shardedClusterInClusterMemberCount(shardCount int, s *status.MongodbShardedSizeStatusInClusters) int {
	if s == nil {
		return 0
	}
	numOverridden := len(s.ShardOverridesInClusters)
	numNonOverridden := max(shardCount-numOverridden, 0)
	total := numNonOverridden * s.TotalShardMongodsInClusters()
	for _, perCluster := range s.ShardOverridesInClusters {
		total += sumClusterCounts(perCluster)
	}
	total += s.TotalConfigServerMongodsInClusters() + s.TotalMongosCountInClusters()
	return total
}

// shardedClusterSpecMemberCount totals the desired in-Kubernetes mongod/mongos processes described by
// the ShardedCluster spec.
func (m *MongoDB) shardedClusterSpecMemberCount() int {
	total := 0
	for i := 0; i < m.Spec.ShardCount; i++ {
		if members, overridden := m.shardOverrideMembers(m.ShardName(i)); overridden {
			total += members
		} else {
			total += m.Spec.MongodsPerShardCount
		}
	}
	total += m.Spec.ConfigServerCount + m.Spec.MongosCount
	return total
}

// shardOverrideMembers returns the overridden member count for the given shard (matched by K8s
// StatefulSet name) and whether such an override with an explicit member count exists.
func (m *MongoDB) shardOverrideMembers(shardName string) (int, bool) {
	for i := range m.Spec.ShardOverrides {
		override := m.Spec.ShardOverrides[i]
		if override.Members == nil {
			continue
		}
		if slices.Contains(override.ShardNames, shardName) {
			return *override.Members, true
		}
	}
	return 0, false
}

// applyComputedShardedClusterMigrationStatus is the ShardedCluster analogue of applyComputedReplicaSetMigrationStatus
func (m *MongoDB) applyComputedShardedClusterMigrationStatus(phase status.Phase, priorK8sMemberCount int) {
	extCount := len(m.Spec.GetExternalMembers())

	if extCount == 0 {
		// See applyComputedReplicaSetMigrationStatus: the migration is only finished once the
		// reconcile that removes the last VM processes has succeeded.
		if phase != status.PhaseRunning {
			return
		}
		meta.RemoveStatusCondition(&m.Status.Conditions, status.ConditionNetworkConnectivityVerified)
		m.Status.MigrationObservedExternalMembersCount = nil
		// Only flip Migrating to False if migration was previously active.
		if cond := meta.FindStatusCondition(m.Status.Conditions, status.ConditionMigrating); cond != nil && cond.Status == metav1.ConditionTrue {
			meta.SetStatusCondition(&m.Status.Conditions, status.MigratingCondition(false, ""))
		}
		return
	}

	isDryRun := m.IsMigrationDryRun()
	// The spec's desired in-cluster member count (the fixed target), analogous to ReplicaSet's spec.Members.
	desiredK8sMembers := m.shardedClusterSpecMemberCount()

	migratingReason := status.ComputeMigratingConditionReason(isDryRun, extCount, m.Status.MigrationObservedExternalMembersCount, desiredK8sMembers, priorK8sMemberCount)

	meta.SetStatusCondition(&m.Status.Conditions, status.MigratingCondition(true, migratingReason))
}

func (m *MongoDB) UpdateStatus(phase status.Phase, statusOptions ...status.Option) {
	m.Status.UpdateCommonFields(phase, m.GetGeneration(), statusOptions...)

	if option, exists := status.GetOption(statusOptions, status.BackupStatusOption{}); exists {
		if m.Status.BackupStatus == nil {
			m.Status.BackupStatus = &BackupStatus{}
		}
		m.Status.BackupStatus.StatusName = option.(status.BackupStatusOption).Value().(string)
	}

	if option, exists := status.GetOption(statusOptions, status.WarningsOption{}); exists {
		m.Status.Warnings = append(m.Status.Warnings, option.(status.WarningsOption).Warnings...)
	}
	if option, exists := status.GetOption(statusOptions, status.BaseUrlOption{}); exists {
		m.Status.Link = option.(status.BaseUrlOption).BaseUrl
	}
	if option, exists := status.GetOption(statusOptions, status.ProjectIdOption{}); exists {
		m.Status.ProjectId = option.(status.ProjectIdOption).ProjectId
	}
	switch m.Spec.ResourceType {
	case ReplicaSet:
		// Capture the last-reconciled member count before overwriting it below, so the migration
		// reason can detect "Extending" (spec.members exceeds the previously reconciled count).
		priorStatusMembers := m.Status.Members
		if option, exists := status.GetOption(statusOptions, status.ReplicaSetMembersOption{}); exists {
			m.Status.Members = option.(status.ReplicaSetMembersOption).Members
		}
		m.applyComputedReplicaSetMigrationStatus(phase, priorStatusMembers)
	case ShardedCluster:
		// Capture the previously-reconciled in-cluster member count before the size option overwrites
		// SizeStatusInClusters below, so the migration reason can detect active provisioning ("Extending").
		// Use the last-reconciled shard count (m.Status.ShardCount), not m.Spec.ShardCount: the status
		// size maps describe the previous topology, so interpreting them with a just-increased spec shard
		// count would overcount the prior (multiplying the new shard count by the old per-shard
		// distribution) and hide "Extending" when a whole new shard is being added.
		priorK8sMemberCount := shardedClusterInClusterMemberCount(m.Status.ShardCount, m.Status.SizeStatusInClusters)
		if option, exists := status.GetOption(statusOptions, status.ShardedClusterSizeConfigOption{}); exists {
			if sizeConfig := option.(status.ShardedClusterSizeConfigOption).SizeConfig; sizeConfig != nil {
				m.Status.MongodbShardedClusterSizeConfig = *sizeConfig
			}
		}
		if option, exists := status.GetOption(statusOptions, status.ShardedClusterSizeStatusInClustersOption{}); exists {
			if sizeConfigInClusters := option.(status.ShardedClusterSizeStatusInClustersOption).SizeConfigInClusters; sizeConfigInClusters != nil {
				m.Status.SizeStatusInClusters = sizeConfigInClusters
			}
		}
		m.applyComputedShardedClusterMigrationStatus(phase, priorK8sMemberCount)
	}

	if option, exists := status.GetOption(statusOptions, status.MigrationStatusOption{}); exists {
		c := option.(status.MigrationStatusOption).Condition
		c.ObservedGeneration = m.GetGeneration()
		_ = meta.SetStatusCondition(&m.Status.Conditions, c)
	}

	if phase == status.PhaseRunning {
		m.Status.Version = m.Spec.Version
		m.Status.FeatureCompatibilityVersion = m.CalculateFeatureCompatibilityVersion()
		m.Status.Message = ""
		// Only track the observed external-member count while a migration is in progress. When no
		// external members remain, leave it nil so migration status is fully cleared (see
		// applyComputedReplicaSetMigrationStatus).
		if extCount := len(m.Spec.GetExternalMembers()); extCount > 0 {
			m.Status.MigrationObservedExternalMembersCount = new(extCount)
		}

		switch m.Spec.ResourceType {
		case ShardedCluster:
			m.Status.ShardCount = m.Spec.ShardCount
		}
	}
}

// SetStatusCondition adds the given condition to the resource status, or updates it if one
// of the same type is already there. This only changes the in-memory object. Conditions
// don't necessarily change the resource's overall phase, because a failing cert renewal
// doesn't mean the MongoDB resource is not ready.
func (m *MongoDB) SetStatusCondition(condition metav1.Condition) {
	condition.ObservedGeneration = m.GetGeneration()
	meta.SetStatusCondition(&m.Status.Conditions, condition)
}

// SetCertificateRenewals records the next automatic renewal of the operator-managed leaf
// certificates on the resource status. This only changes the in-memory object; the controllers
// persist it along with the rest of the status.
func (m *MongoDB) SetCertificateRenewals(renewals *status.CertificateRenewalStatus) {
	m.Status.CertificateRenewals = renewals
}

func (m *MongoDB) SetWarnings(warnings []status.Warning, _ ...status.Option) {
	m.Status.Warnings = warnings
}

func (m *MongoDB) AddWarningIfNotExists(warning status.Warning) {
	m.Status.Warnings = status.Warnings(m.Status.Warnings).AddIfNotExists(warning)
}

func (m *MongoDB) GetStatus(...status.Option) any {
	return m.Status
}

func (m *MongoDB) GetStatusWarnings() []status.Warning {
	return m.Status.Warnings
}

func (m *MongoDB) GetCommonStatus(...status.Option) *status.Common {
	return &m.Status.Common
}

func (m *MongoDB) GetPhase() status.Phase {
	return m.Status.Phase
}

func (m *MongoDB) GetStatusPath(...status.Option) string {
	return "/status"
}

// GetProject returns the name of the ConfigMap containing the information about connection to OM/CM, returns empty string if
// neither CloudManager not OpsManager configmap is set
func (c *ConnectionSpec) GetProject() string {
	// the contract is that either ops manager or cloud manager must be provided - the controller must validate this
	if c.OpsManagerConfig.ConfigMapRef.Name != "" {
		return c.OpsManagerConfig.ConfigMapRef.Name
	}
	if c.CloudManagerConfig.ConfigMapRef.Name != "" {
		return c.CloudManagerConfig.ConfigMapRef.Name
	}
	return ""
}

// InitDefaults makes sure the MongoDB resource has correct state after initialization:
// - prevents any references from having nil values.
// - makes sure the spec is in correct state
//
// should not be called directly, used in tests and unmarshalling
func (m *MongoDB) InitDefaults() {
	// al resources have a pod spec
	if m.Spec.PodSpec == nil {
		m.Spec.PodSpec = NewMongoDbPodSpec()
	}

	if m.Spec.ResourceType == ShardedCluster {
		if m.Spec.ConfigSrvPodSpec == nil {
			m.Spec.ConfigSrvPodSpec = NewMongoDbPodSpec()
		}
		if m.Spec.MongosPodSpec == nil {
			m.Spec.MongosPodSpec = NewMongoDbPodSpec()
		}
		if m.Spec.ShardPodSpec == nil {
			m.Spec.ShardPodSpec = NewMongoDbPodSpec()
		}
		if m.Spec.ConfigSrvSpec == nil {
			m.Spec.ConfigSrvSpec = &ShardedClusterComponentSpec{}
		}
		if m.Spec.MongosSpec == nil {
			m.Spec.MongosSpec = &ShardedClusterComponentSpec{}
		}
		if m.Spec.ShardSpec == nil {
			m.Spec.ShardSpec = &ShardedClusterComponentSpec{}
		}

	}

	if m.Spec.Connectivity == nil {
		m.Spec.Connectivity = NewConnectivity()
	}

	m.Spec.Security = EnsureSecurity(m.Spec.Security)

	if m.IsRoleAppDB() {
		m.Spec.Security.Authentication = &Authentication{
			Enabled:            true,
			Modes:              []AuthMode{util.SCRAM},
			IgnoreUnknownUsers: true,
		}
	}

	if m.Spec.OpsManagerConfig == nil {
		m.Spec.OpsManagerConfig = NewOpsManagerConfig()
	}

	if m.Spec.CloudManagerConfig == nil {
		m.Spec.CloudManagerConfig = NewOpsManagerConfig()
	}

	// ProjectName defaults to the name of the resource
	m.Spec.ProjectName = m.Name
}

func (m *MongoDB) ObjectKey() client.ObjectKey {
	return kube.ObjectKey(m.Namespace, m.Name)
}

// ldapFieldMapping holds both directions of a single field conversion so they stay co-located.
type ldapFieldMapping struct {
	toAC func(*Ldap, *ldap.Ldap)
	toCR func(*ldap.Ldap, *Ldap)
}

// ldapField creates a bidirectional mapping for fields that copy directly between CR and AC.
func ldapField[T any](getCR func(*Ldap) *T, getAC func(*ldap.Ldap) *T) ldapFieldMapping {
	return ldapFieldMapping{
		toAC: func(c *Ldap, a *ldap.Ldap) { *getAC(a) = *getCR(c) },
		toCR: func(a *ldap.Ldap, c *Ldap) { *getCR(c) = *getAC(a) },
	}
}

// ldapCustomField creates a bidirectional mapping for fields that require custom conversion logic.
func ldapCustomField(toAC func(*Ldap, *ldap.Ldap), toCR func(*ldap.Ldap, *Ldap)) ldapFieldMapping {
	return ldapFieldMapping{toAC: toAC, toCR: toCR}
}

var ldapFieldMappings = []ldapFieldMapping{
	// Simple fields: same type, direct copy.
	ldapField(func(c *Ldap) *string { return &c.BindQueryUser }, func(a *ldap.Ldap) *string { return &a.BindQueryUser }),
	ldapField(func(c *Ldap) *string { return &c.AuthzQueryTemplate }, func(a *ldap.Ldap) *string { return &a.AuthzQueryTemplate }),
	ldapField(func(c *Ldap) *string { return &c.UserToDNMapping }, func(a *ldap.Ldap) *string { return &a.UserToDnMapping }),
	ldapField(func(c *Ldap) *int { return &c.TimeoutMS }, func(a *ldap.Ldap) *int { return &a.TimeoutMS }),
	ldapField(func(c *Ldap) *int { return &c.UserCacheInvalidationInterval }, func(a *ldap.Ldap) *int { return &a.UserCacheInvalidationInterval }),

	// Fields requiring custom conversion logic.
	ldapCustomField(
		func(c *Ldap, a *ldap.Ldap) {
			a.ValidateLDAPServerConfig = true
			if c.ValidateLDAPServerConfig != nil {
				a.ValidateLDAPServerConfig = *c.ValidateLDAPServerConfig
			}
		},
		func(a *ldap.Ldap, c *Ldap) { c.ValidateLDAPServerConfig = &a.ValidateLDAPServerConfig },
	),
	ldapCustomField(
		func(c *Ldap, a *ldap.Ldap) { a.Servers = strings.Join(c.Servers, ",") },
		func(a *ldap.Ldap, c *Ldap) {
			if a.Servers == "" {
				return
			}
			parts := strings.Split(a.Servers, ",")
			for i := range parts {
				parts[i] = strings.TrimSpace(parts[i])
			}
			c.Servers = parts
		},
	),
	ldapCustomField(
		func(c *Ldap, a *ldap.Ldap) { a.TransportSecurity = string(GetTransportSecurity(c)) },
		func(a *ldap.Ldap, c *Ldap) {
			if a.TransportSecurity != "" {
				ts := TransportSecurity(a.TransportSecurity)
				c.TransportSecurity = &ts
			}
		},
	),
}

// GetLDAP converts the CR LDAP spec to the AC representation. See ConvertACLdapToCR for the reverse.
func (m *MongoDB) GetLDAP(password, caContents string) *ldap.Ldap {
	if !m.IsLDAPEnabled() {
		return nil
	}
	mdbLdap := m.Spec.Security.Authentication.Ldap
	ac := &ldap.Ldap{
		BindQueryPassword:  password,
		CaFileContents:     caContents,
		BindMethod:         "simple", // TODO: Enable LDAP SASL bind method
		BindSaslMechanisms: "",
	}
	for _, f := range ldapFieldMappings {
		f.toAC(mdbLdap, ac)
	}
	return ac
}

// ConvertACLdapToCR converts an AC LDAP config to the CR representation. See GetLDAP for the reverse.
// BindQuerySecretRef and CAConfigMapRef must be set by the caller — they reference K8s resources not present in the AC.
func ConvertACLdapToCR(l *ldap.Ldap) *Ldap {
	if l == nil {
		return nil
	}
	cr := &Ldap{}
	for _, f := range ldapFieldMappings {
		f.toCR(l, cr)
	}
	return cr
}

// ExternalAccessConfiguration holds the custom Service override that will be merged into the operator created one.
type ExternalAccessConfiguration struct {
	// Provides a way to override the default (NodePort) Service
	// +optional
	ExternalService ExternalServiceConfiguration `json:"externalService,omitempty"`

	// An external domain that is used for exposing MongoDB to the outside world.
	// +optional
	ExternalDomain *string `json:"externalDomain,omitempty"`
}

// ExternalServiceConfiguration is a wrapper for the Service spec object.
type ExternalServiceConfiguration struct {
	// A wrapper for the Service spec object.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	SpecWrapper *v1.ServiceSpecWrapper `json:"spec"`

	// A map of annotations that shall be added to the externally available Service.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// InternalConnectivityConfiguration holds customizations for the internal Services
// the operator creates for MongoDB pods (the "<pod>-svc" per-pod Services in
// multi-cluster topologies).
type InternalConnectivityConfiguration struct {
	// Annotations is a map of annotations merged onto the multi-cluster per-pod internal
	// Services ("<pod>-svc") created by the operator. The operator merges these annotations onto
	// the Services at creation and reconcile time and preserves annotations applied by other
	// tools. Annotations support the same per-pod placeholder substitution as
	// spec.externalAccess.externalService.annotations.
	// Note: this field is accepted but has no effect on single-cluster deployments.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

func GetTransportSecurity(mdbLdap *Ldap) TransportSecurity {
	transportSecurity := TransportSecurityNone
	if mdbLdap.TransportSecurity != nil && strings.ToLower(string(*mdbLdap.TransportSecurity)) != "none" {
		transportSecurity = TransportSecurityTLS
	}
	return transportSecurity
}

type MongoDbPodSpec struct {
	ContainerResourceRequirements `json:"-"`

	// +kubebuilder:pruning:PreserveUnknownFields
	PodTemplateWrapper v1.PodTemplateSpecWrapper `json:"podTemplate,omitempty"`
	// Note, this field is not serialized in the CRD, it's only present here because of the
	// way we currently set defaults for this field in the operator, similar to "ContainerResourceRequirements"

	PodAntiAffinityTopologyKey string `json:"-"`

	// Note, that this field is used by MongoDB resources only, let's keep it here for simplicity
	Persistence *v1.Persistence `json:"persistence,omitempty"`
}

func (m *MongoDbPodSpec) IsAgentImageOverridden() bool {
	if m.PodTemplateWrapper.PodTemplate != nil && isAgentImageOverriden(m.PodTemplateWrapper.PodTemplate.Spec.Containers) {
		return true
	}
	return false
}

type ContainerResourceRequirements struct {
	CpuLimit       string
	CpuRequests    string
	MemoryLimit    string
	MemoryRequests string
}

// This is a struct providing the opportunity to customize the pod created under the hood.
// It naturally delegates to inner object and provides some defaults that can be overriden in each specific case
// TODO remove in favor or 'StatefulSetHelper.setPodSpec(podSpec, defaultPodSpec)'
type PodSpecWrapper struct {
	MongoDbPodSpec
	// These are the default values, unfortunately Golang doesn't provide the possibility to inline default values into
	// structs so use the operator.NewDefaultPodSpec constructor for this
	Default MongoDbPodSpec
}

func (p PodSpecWrapper) GetCpuOrDefault() string {
	if p.CpuLimit == "" && p.CpuRequests == "" {
		return p.Default.CpuLimit
	}
	return p.CpuLimit
}

func (p PodSpecWrapper) GetMemoryOrDefault() string {
	// We don't set default if either Memory requests or Memory limits are specified by the User
	if p.MemoryLimit == "" && p.MemoryRequests == "" {
		return p.Default.MemoryLimit
	}
	return p.MemoryLimit
}

func (p PodSpecWrapper) GetCpuRequestsOrDefault() string {
	if p.CpuRequests == "" && p.CpuLimit == "" {
		return p.Default.CpuRequests
	}
	return p.CpuRequests
}

func (p PodSpecWrapper) GetMemoryRequestsOrDefault() string {
	// We don't set default if either Memory requests or Memory limits are specified by the User
	// otherwise it's possible to get failed Statefulset (e.g. the user specified limits of 200M but we default
	// requests to 500M though requests must be less than limits)
	if p.MemoryRequests == "" && p.MemoryLimit == "" {
		return p.Default.MemoryRequests
	}
	return p.MemoryRequests
}

func (p PodSpecWrapper) GetTopologyKeyOrDefault() string {
	if p.PodAntiAffinityTopologyKey == "" {
		return p.Default.PodAntiAffinityTopologyKey
	}
	return p.PodAntiAffinityTopologyKey
}

func (p PodSpecWrapper) SetCpu(cpu string) PodSpecWrapper {
	p.CpuLimit = cpu
	return p
}

func (p PodSpecWrapper) SetMemory(memory string) PodSpecWrapper {
	p.MemoryLimit = memory
	return p
}

func (p PodSpecWrapper) SetTopology(topology string) PodSpecWrapper {
	p.PodAntiAffinityTopologyKey = topology
	return p
}

func GetStorageOrDefault(config *v1.PersistenceConfig, defaultConfig v1.PersistenceConfig) string {
	if config == nil || config.Storage == "" {
		return defaultConfig.Storage
	}
	return config.Storage
}

// Create a MongoDbPodSpec reference without any nil references
// used to initialize any MongoDbPodSpec fields with valid values
// in order to prevent panicking at runtime.
func NewMongoDbPodSpec() *MongoDbPodSpec {
	return &MongoDbPodSpec{}
}

// Replicas returns the number of "user facing" replicas of the MongoDB resource. This method can be used for
// constructing the mongodb URL for example.
// 'Members' would be a more consistent function but go doesn't allow to have the same
func (m *MongoDbSpec) Replicas() int {
	var replicasCount int
	switch m.ResourceType {
	case Standalone:
		replicasCount = 1
	case ReplicaSet:
		replicasCount = m.Members
	case ShardedCluster:
		replicasCount = m.MongosCount
	default:
		panic("Unknown type of resource!")
	}
	return replicasCount
}

func (m *MongoDbSpec) GetSecurityAuthenticationModes() []string {
	return m.GetSecurity().Authentication.GetModes()
}

func (m *MongoDbSpec) GetResourceType() ResourceType {
	return m.ResourceType
}

func (d *DbCommonSpec) IsSecurityTLSConfigEnabled() bool {
	return d.GetSecurity().IsTLSEnabled()
}

func (m *MongoDbSpec) GetFeatureCompatibilityVersion() *string {
	return m.FeatureCompatibilityVersion
}

func NewConnectivity() *MongoDBConnectivity {
	return &MongoDBConnectivity{}
}

// PrivateCloudConfig returns and empty `PrivateCloudConfig` object
func NewOpsManagerConfig() *PrivateCloudConfig {
	return &PrivateCloudConfig{}
}

func EnsureSecurity(sec *Security) *Security {
	if sec == nil {
		sec = newSecurity()
	}
	if sec.TLSConfig == nil {
		sec.TLSConfig = &TLSConfig{}
	}
	if sec.Roles == nil {
		sec.Roles = make([]MongoDBRole, 0)
	}
	if sec.RoleRefs == nil {
		sec.RoleRefs = make([]MongoDBRoleRef, 0)
	}
	return sec
}

func newAuthentication() *Authentication {
	return &Authentication{Modes: []AuthMode{}}
}

func newSecurity() *Security {
	return &Security{TLSConfig: &TLSConfig{}}
}

// BuildConnectionString returns a string with a connection string for this resource.
func (m *MongoDB) BuildConnectionString(username, password, connectionStringDatabase string, scheme connectionstring.Scheme, connectionParams map[string]string) string {
	builder := NewMongoDBConnectionStringBuilder(*m, nil)
	return builder.BuildConnectionString(username, password, connectionStringDatabase, scheme, connectionParams)
}

func (m *MongoDB) GetAuthenticationModes() []string {
	return m.Spec.Security.Authentication.GetModes()
}

func (m *MongoDB) CalculateFeatureCompatibilityVersion() string {
	return fcv.CalculateFeatureCompatibilityVersion(m.Spec.Version, m.Status.FeatureCompatibilityVersion, m.Spec.FeatureCompatibilityVersion)
}

func (m *MongoDB) ShardNames() []string {
	shardNames := make([]string, m.Spec.ShardCount)
	for shardIdx := 0; shardIdx < m.Spec.ShardCount; shardIdx++ {
		shardNames[shardIdx] = m.ShardName(shardIdx)
	}
	return shardNames
}

func (m *MongoDbSpec) IsInChangeVersion(lastSpec *MongoDbSpec) bool {
	if lastSpec != nil && (lastSpec.Version != m.Version) {
		return true
	}
	return false
}

func (m *MongoDbSpec) GetTopology() string {
	if m.Topology == "" {
		return ClusterTopologySingleCluster
	}
	return m.Topology
}

func (m *MongoDbSpec) IsMultiCluster() bool {
	return m.GetTopology() == ClusterTopologyMultiCluster
}

func (m *MongoDbSpec) GetShardClusterSpecList() ClusterSpecList {
	if m.IsMultiCluster() {
		return m.ShardSpec.ClusterSpecList
	} else {
		return ClusterSpecList{
			{
				ClusterName:  multicluster.LegacyCentralClusterName,
				Members:      m.MongodsPerShardCount,
				MemberConfig: m.MemberConfig,
			},
		}
	}
}

func (m *MongoDbSpec) GetMongosClusterSpecList() ClusterSpecList {
	if m.IsMultiCluster() {
		return m.MongosSpec.ClusterSpecList
	} else {
		return ClusterSpecList{
			{
				ClusterName:                 multicluster.LegacyCentralClusterName,
				Members:                     m.MongosCount,
				ExternalAccessConfiguration: m.ExternalAccessConfiguration,
			},
		}
	}
}

func (m *MongoDbSpec) GetConfigSrvClusterSpecList() ClusterSpecList {
	if m.IsMultiCluster() {
		return m.ConfigSrvSpec.ClusterSpecList
	} else {
		return ClusterSpecList{
			{
				ClusterName:  multicluster.LegacyCentralClusterName,
				Members:      m.ConfigServerCount,
				MemberConfig: m.MemberConfig,
			},
		}
	}
}

type MongoDBConnectionStringBuilder struct {
	MongoDB
	hostnames []string
}

// NewMongoDBConnectionStringBuilder creates a new instance of MongoDBConnectionStringBuilder.
// Parameters:
//   - mdb: The MongoDB resource object containing the configuration and metadata for the MongoDB instance.
//   - hostnames: A slice of strings representing the hostnames to be included in the connection string,
//     if this parameter is passed then no other hostnames will be generated or used.
func NewMongoDBConnectionStringBuilder(mdb MongoDB, hostnames []string) *MongoDBConnectionStringBuilder {
	return &MongoDBConnectionStringBuilder{
		MongoDB:   mdb,
		hostnames: hostnames,
	}
}

func (m *MongoDBConnectionStringBuilder) BuildConnectionString(username, password, connectionStringDatabase string, scheme connectionstring.Scheme, connectionParams map[string]string) string {
	name := m.Name
	// Both connection strings are built from the mongos tier for a sharded cluster, so the external
	// domain must be resolved from spec.mongos.externalAccess too, not only from the top-level field.
	// EffectiveExternalDomain still falls back to spec.externalAccess for the mongos tier. The member
	// cluster is left empty on purpose: a connection string is cluster-agnostic, so per-cluster
	// clusterSpecList domains are not honoured here.
	externalDomain := m.Spec.GetExternalDomain()
	if m.IsShardedCluster() {
		name = m.MongosRsName()
		externalDomain = m.Spec.EffectiveExternalDomain(m.Spec.MongosSpec, TierMongos, "")
	} else if m.IsReplicaSet() {
		name = m.GetReplicaSetName()
	}

	builder := connectionstring.Builder().
		SetName(name).
		SetNamespace(m.Namespace).
		SetUsername(username).
		SetPassword(password).
		SetReplicas(m.Spec.Replicas()).
		SetService(m.ServiceName()).
		SetPort(m.Spec.GetAdditionalMongodConfig().GetPortOrDefault()).
		SetVersion(m.Spec.GetMongoDBVersion()).
		SetAuthenticationModes(m.Spec.GetSecurityAuthenticationModes()).
		SetClusterDomain(m.Spec.GetClusterDomain()).
		SetExternalDomain(externalDomain).
		SetIsReplicaSet(m.Spec.ResourceType == ReplicaSet).
		SetIsTLSEnabled(m.Spec.IsSecurityTLSConfigEnabled()).
		SetConnectionParams(connectionParams).
		SetScheme(scheme).
		SetHostnames(m.hostnames).
		SetConnectionStringDatabase(connectionStringDatabase)

	return builder.Build()
}

// MongodbCleanUpOptions implements the required interface to be passed
// to the DeleteAllOf function, this cleans up resources of a given type with
// the provided Labels in a specific Namespace.
type MongodbCleanUpOptions struct {
	Namespace string
	Labels    map[string]string
}

func (m *MongodbCleanUpOptions) ApplyToDeleteAllOf(opts *client.DeleteAllOfOptions) {
	opts.Namespace = m.Namespace
	opts.LabelSelector = labels.SelectorFromValidatedSet(m.Labels)
}

func (m ClusterSpecList) GetExternalAccessConfigurationForMemberCluster(clusterName string) *ExternalAccessConfiguration {
	for _, csl := range m {
		if csl.ClusterName == clusterName {
			return csl.ExternalAccessConfiguration
		}
	}

	return nil
}

func (m ClusterSpecList) GetInternalConnectivityConfigurationForMemberCluster(clusterName string) *InternalConnectivityConfiguration {
	for _, csl := range m {
		if csl.ClusterName == clusterName {
			return csl.InternalConnectivity
		}
	}

	return nil
}

func (m ClusterSpecList) GetExternalDomainForMemberCluster(clusterName string) *string {
	if cfg := m.GetExternalAccessConfigurationForMemberCluster(clusterName); cfg != nil {
		return cfg.ExternalDomain
	}

	return nil
}

func (m ClusterSpecList) IsExternalDomainSpecifiedInClusterSpecList() bool {
	for _, item := range m {
		externalAccess := item.ExternalAccessConfiguration
		if externalAccess != nil && externalAccess.ExternalDomain != nil {
			return true
		}
	}

	return false
}

func (m *MongoDB) IsReconciliationDisabled() bool {
	return m.Annotations[util.DisableReconciliationAnnotation] == "true"
}

// ShardedClusterTier identifies one tier of a sharded cluster. It lets external-access resolution be
// shared by the sharded controller and the construct package while keeping this package free of any
// dependency on construct's StsType.
type ShardedClusterTier string

const (
	TierConfigSrv ShardedClusterTier = "configSrv"
	TierMongos    ShardedClusterTier = "mongos"
	TierShard     ShardedClusterTier = "shard"
)

// EffectiveExternalAccessConfiguration returns the external access configuration in force for one
// tier of a sharded cluster in one member cluster, in precedence order:
//
//  1. spec.<tier>.clusterSpecList[i].externalAccess  — per member cluster, multi-cluster
//  2. spec.<tier>.externalAccess                     — per-tier, either topology
//  3. spec.externalAccess                            — top level: mongos in single-cluster, any tier in multi-cluster
//  4. nil
//
// Step 3 reproduces the behaviour that predates the per-tier field exactly. In single-cluster only
// mongos honours the top-level field, which is why config servers and shards were never externally
// addressable there: see GetShardClusterSpecList and GetConfigSrvClusterSpecList, which synthesize a
// single-cluster list and drop ExternalAccessConfiguration, while GetMongosClusterSpecList keeps it.
func (m *MongoDbSpec) EffectiveExternalAccessConfiguration(component *ShardedClusterComponentSpec, tier ShardedClusterTier, memberClusterName string) *ExternalAccessConfiguration {
	if component != nil {
		if cfg := component.ClusterSpecList.GetExternalAccessConfigurationForMemberCluster(memberClusterName); cfg != nil {
			return cfg
		}
		if component.ExternalAccessConfiguration != nil {
			return component.ExternalAccessConfiguration
		}
	}

	if m.IsMultiCluster() || tier == TierMongos {
		return m.ExternalAccessConfiguration
	}

	return nil
}

// EffectiveExternalDomain is the external domain of EffectiveExternalAccessConfiguration, or nil.
func (m *MongoDbSpec) EffectiveExternalDomain(component *ShardedClusterComponentSpec, tier ShardedClusterTier, memberClusterName string) *string {
	if cfg := m.EffectiveExternalAccessConfiguration(component, tier, memberClusterName); cfg != nil {
		return cfg.ExternalDomain
	}

	return nil
}

// EffectiveInternalConnectivityAnnotations returns the annotations in force for one component
// of the resource in one member cluster, merging (per key, more specific wins):
//  1. spec.internalConnectivity.annotations  (top level)
//  2. component.InternalConnectivity.Annotations (spec.shard/configSrv/mongos), when component != nil
//  3. component.ClusterSpecList[<memberClusterName>].InternalConnectivity.Annotations
//
// Unlike EffectiveExternalAccessConfiguration there is no single-cluster mongos-only restriction:
// the top-level value applies to all internal Services of the resource. Returns nil when no
// annotations are configured at any level.
func (m *MongoDbSpec) EffectiveInternalConnectivityAnnotations(component *ShardedClusterComponentSpec, memberClusterName string) map[string]string {
	topLevel := m.GetInternalConnectivityAnnotations()

	// Replica sets (component == nil) have no per-component level, and in the MongoDB kind
	// multi-cluster topologies are sharded-only, so there is no clusterSpecList to consult here.
	var moreSpecific map[string]string
	if component != nil {
		if component.InternalConnectivity != nil {
			moreSpecific = component.InternalConnectivity.Annotations
		}
		if cfg := component.ClusterSpecList.GetInternalConnectivityConfigurationForMemberCluster(memberClusterName); cfg != nil {
			moreSpecific = merge.StringToStringMap(moreSpecific, cfg.Annotations)
		}
	}

	return merge.StringToStringMap(topLevel, moreSpecific)
}
