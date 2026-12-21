package role

import (
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
)

type ClusterMongoDBRoleBuilder struct {
	name        string
	finalizers  []string
	annotations map[string]string
	mongoDBRole mdb.MongoDBRole
}

func DefaultClusterMongoDBRoleBuilder() *ClusterMongoDBRoleBuilder {
	return &ClusterMongoDBRoleBuilder{
		name:       "default-role",
		finalizers: []string{},
		mongoDBRole: mdb.MongoDBRole{
			Role:                       "default-role",
			AuthenticationRestrictions: nil,
			Db:                         "admin",
			Privileges:                 nil,
			Roles: []mdb.InheritedRole{
				{
					Role: "readWrite",
					Db:   "admin",
				},
			},
		},
		annotations: map[string]string{},
	}
}

func (b *ClusterMongoDBRoleBuilder) Build() *ClusterMongoDBRole {
	return &ClusterMongoDBRole{
		Name:        b.name,
		Finalizers:  b.finalizers,
		Annotations: b.annotations,
		Spec: ClusterMongoDBRoleSpec{
			MongoDBRole: b.mongoDBRole,
		},
	}
}
