// Package resourcenames centralises the names of resources used for MCK multi-cluster
// configuration. These names form a contract shared by the kubectl plugin and the operator.
//
// Member-side ServiceAccount names use the mck-member prefix and the operator's permission
// objects are named mck:member:<purpose>:<operator namespace>. Central-side per-cluster
// names (MemberCluster CR metadata.name and the credential Secret derived from it via
// MemberClusterCredentialSecretName) use the RFC 1123 member cluster name, not the logical
// spec.clusterName.
package resourcenames

import (
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

const (
	// memberClusterResourceName is the fixed base name (mck-member) shared by the
	// member ServiceAccounts and token Secret; each appends its own suffix (-sa, -token, ...).
	memberClusterResourceName = "mck-member"

	// MemberClusterIdentityConfigMapName is the name of the ConfigMap rendered onto each
	// member cluster carrying the logical name of that cluster — the operator's
	// identity for the cluster it runs on.
	MemberClusterIdentityConfigMapName = "mck-member-cluster"

	// MemberClusterIdentityClusterNameKey is the data key in the
	// MemberClusterIdentityConfigMapName ConfigMap holding the member cluster's logical
	// name.
	MemberClusterIdentityClusterNameKey = "clusterName"
)

// MemberClusterTokenSecretName returns the name of the long-lived ServiceAccount token Secret on the
// member cluster for the operator's member ServiceAccount (mck-member-sa).
func MemberClusterTokenSecretName() string {
	return memberClusterResourceName + "-token"
}

// workloadServiceAccount pairs the fixed member-side SA name with the fixed helm-install
// SA name.
type workloadServiceAccount struct {
	memberName      string
	baseInstallName string
}

var (
	WorkloadAppDBServiceAccount            = workloadServiceAccount{memberName: memberClusterResourceName + "-appdb", baseInstallName: util.AppDBServiceAccount}
	WorkloadDatabasePodsServiceAccount     = workloadServiceAccount{memberName: memberClusterResourceName + "-database-pods", baseInstallName: util.MongoDBServiceAccount}
	WorkloadOpsManagerServiceAccount       = workloadServiceAccount{memberName: memberClusterResourceName + "-ops-manager", baseInstallName: util.OpsManagerServiceAccount}
	WorkloadMetricsForwarderServiceAccount = workloadServiceAccount{memberName: memberClusterResourceName + "-metrics-forwarder", baseInstallName: util.MetricsForwarderServiceAccount}
)

// Name returns the ServiceAccount name for this workload. baseInstall selects the fixed SA
// name provided by the base installation (helm/OLM); otherwise the fixed member-side
// mck-member-* name is used (identical on every member cluster).
func (w workloadServiceAccount) Name(baseInstall bool) string {
	if baseInstall {
		return w.baseInstallName
	}
	return w.memberName
}
