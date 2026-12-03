package featuregate

import (
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

// ClusterMongoDBRolesGate reports whether the operator may use ClusterMongoDBRole
// resources: the ServiceAccount on the given member cluster must be able to read them.
type ClusterMongoDBRolesGate struct {
	*RBACGate
}

func NewClusterMongoDBRolesGate(clusterName string, provider *multicluster.Provider) *ClusterMongoDBRolesGate {
	return &ClusterMongoDBRolesGate{
		RBACGate: NewRBACGate(clusterName, provider, RBACRequirement{
			Group:    "mongodb.com",
			Resource: "clustermongodbroles",
			Verbs:    []string{"get", "list", "watch"},
		}),
	}
}
