package mdbmulti

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstring"
	"github.com/mongodb/mongodb-kubernetes/pkg/dns"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

// defaultTestClusterSpecList returns a deterministic single-cluster spec list of
// 3 members, mirroring the 3-member replica set used by the MongoDB builder test
// corpus in mdb/mongodb_types_test.go.
func defaultTestClusterSpecList() mdb.ClusterSpecList {
	return mdb.ClusterSpecList{
		{ClusterName: "cluster-1", Members: 3},
	}
}

func TestOpsManagerDeploymentName(t *testing.T) {
	m := &MongoDBMultiCluster{}
	m.Name, m.UID = "multi-rs", "uid-1"
	assert.Equal(t, "multi-rs", m.OpsManagerDeploymentName())
	assert.Equal(t, "uid-1", m.TelemetryIdentifier())
}

func TestMongoDBMultiSpecMinimumMajorVersion(t *testing.T) {
	tests := []struct {
		name         string
		DbCommonSpec mdb.DbCommonSpec
		want         uint64
	}{
		{
			name: "non ent",
			DbCommonSpec: mdb.DbCommonSpec{
				Version: "7.1.0",
			},
			want: 7,
		},
		{
			name: "ent",
			DbCommonSpec: mdb.DbCommonSpec{
				Version: "7.0.2-ent",
			},
			want: 7,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &MongoDBMultiSpec{
				DbCommonSpec: tt.DbCommonSpec,
			}
			assert.Equalf(t, tt.want, m.MinimumMajorVersion(), "MinimumMajorVersion()")
		})
	}
}

// TestMongoDBMultiCluster_ConnectionURL_NotSecure mirrors TestMongoDB_ConnectionURL_NotSecure
// for the multi-cluster builder. Multi-cluster hostnames carry no :port suffix (they are
// prebuilt via dns.GetMultiClusterProcessHostnames) and use the <name>-<clusterIdx>-<podIdx>-svc
// naming scheme.
func TestMongoDBMultiCluster_ConnectionURL_NotSecure(t *testing.T) {
	mrs := DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = defaultTestClusterSpecList()

	var cnx string
	cnx = mrs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local,temple-0-2-svc.my-namespace.svc.cluster.local/"+
		"?connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Connection parameters. The default one is overridden
	cnx = mrs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, map[string]string{"connectTimeoutMS": "30000", "readPreference": "secondary"})
	assert.Equal(t, "mongodb://temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local,temple-0-2-svc.my-namespace.svc.cluster.local/"+
		"?connectTimeoutMS=30000&readPreference=secondary&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Custom cluster domain
	mrs = DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{{ClusterName: "cluster-1", Members: 2}}
	mrs.Spec.ClusterDomain = "company.domain.net"
	cnx = mrs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://temple-0-0-svc.my-namespace.svc.company.domain.net,"+
		"temple-0-1-svc.my-namespace.svc.company.domain.net/?connectTimeoutMS=20000&replicaSet=temple"+
		"&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)
}

// TestMongoDBMultiCluster_ConnectionURL_MultiClusterTopology verifies hostnames span all member
// clusters using each cluster's assigned index (ClusterNum assigns indexes in ClusterSpecList order).
func TestMongoDBMultiCluster_ConnectionURL_MultiClusterTopology(t *testing.T) {
	mrs := DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{
		{ClusterName: "member-cluster-1", Members: 2},
		{ClusterName: "member-cluster-2", Members: 1},
	}

	cnx := mrs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local,temple-1-0-svc.my-namespace.svc.cluster.local/"+
		"?connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)
}

// TestMongoDBMultiCluster_ConnectionURL_Secure mirrors TestMongoDB_ConnectionURL_Secure:
// TLS, auth modes, credential encoding, and SRV scheme handling.
func TestMongoDBMultiCluster_ConnectionURL_Secure(t *testing.T) {
	var cnx string

	// Only tls enabled, no auth
	mrs := DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = defaultTestClusterSpecList()
	mrs.Spec.Security.TLSConfig.Enabled = true
	cnx = mrs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local,temple-0-2-svc.my-namespace.svc.cluster.local/?"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=true",
		cnx)

	// New version of Mongodb -> SCRAM-SHA-256
	mrs = DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{{ClusterName: "cluster-1", Members: 2}}
	mrs.Spec.Security.TLSConfig.Enabled = true
	mrs.Spec.Security.Authentication = &mdb.Authentication{Modes: []mdb.AuthMode{util.SCRAM}}
	cnx = mrs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://the_user:the_passwd@temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=true",
		cnx)

	// Old version of Mongodb -> SCRAM-SHA-1. X509 is a second authentication method - user & password are still appended
	mrs = DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{{ClusterName: "cluster-1", Members: 2}}
	mrs.Spec.Version = "3.6.1"
	mrs.Spec.Security.Authentication = &mdb.Authentication{Modes: []mdb.AuthMode{util.SCRAM, util.X509}}
	cnx = mrs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://the_user:the_passwd@temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local/?authMechanism=SCRAM-SHA-1&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Explicit SCRAM-SHA-1 mode -> credentials embedded, authMechanism set by builder, authSource is caller's responsibility
	mrs = DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{{ClusterName: "cluster-1", Members: 2}}
	mrs.Spec.Security.Authentication = &mdb.Authentication{Modes: []mdb.AuthMode{util.SCRAMSHA1, util.MONGODBCR}}
	cnx = mrs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://the_user:the_passwd@temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local/?authMechanism=SCRAM-SHA-1&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Explicit SCRAM-SHA-1 mode with SRV scheme
	cnx = mrs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDBSRV, nil)
	assert.Equal(t, "mongodb+srv://the_user:the_passwd@temple-svc.my-namespace.svc.cluster.local/?authMechanism=SCRAM-SHA-1&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Caller-supplied authSource (as updateConnectionStringSecret always does) is added alongside authMechanism
	cnx = mrs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, map[string]string{"authSource": "testdb"})
	assert.Equal(t, "mongodb://the_user:the_passwd@temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local/?authMechanism=SCRAM-SHA-1&authSource=testdb&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Special symbols in user/password must be encoded
	mrs = DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{{ClusterName: "cluster-1", Members: 2}}
	mrs.Spec.Security.Authentication = &mdb.Authentication{Modes: []mdb.AuthMode{util.SCRAM}}
	cnx = mrs.BuildConnectionString("user/@", "pwd#!@", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://user%2F%40:pwd%23%21%40@temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Caller can override any connection parameters, e.g. "authMechanism"
	cnx = mrs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, map[string]string{"authMechanism": "SCRAM-SHA-1"})
	assert.Equal(t, "mongodb://the_user:the_passwd@temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local/?authMechanism=SCRAM-SHA-1&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// X509 -> no user/password in the url. It's possible to pass user/password in the params though
	mrs = DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{{ClusterName: "cluster-1", Members: 2}}
	mrs.Spec.Security.Authentication = &mdb.Authentication{Modes: []mdb.AuthMode{util.X509}}
	cnx = mrs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local/?connectTimeoutMS=20000&replicaSet=temple&"+
		"serverSelectionTimeoutMS=20000&ssl=false", cnx)

	// username + password must both be provided if scram is enabled
	mrs = DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{{ClusterName: "cluster-1", Members: 2}}
	mrs.Spec.Security.Authentication = &mdb.Authentication{Modes: []mdb.AuthMode{util.SCRAM}}
	cnx = mrs.BuildConnectionString("the_user", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	cnx = mrs.BuildConnectionString("", "the_password", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	cnx = mrs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://temple-0-0-svc.my-namespace.svc.cluster.local,"+
		"temple-0-1-svc.my-namespace.svc.cluster.local/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)
}

// TestMongoDBMultiCluster_ConnectionURL_ExternalDomain mirrors TestMongoDBConnectionURLExternalDomainWithAuth:
// per-cluster external domains flow through GetExternalDomainForMemberCluster into the hostnames.
func TestMongoDBMultiCluster_ConnectionURL_ExternalDomain(t *testing.T) {
	az1Domain := "az1.example.com"
	az2Domain := "az2.example.com"

	mrs := DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{
		{ClusterName: "cluster-1", Members: 2, ExternalAccessConfiguration: &mdb.ExternalAccessConfiguration{ExternalDomain: &az1Domain}},
		{ClusterName: "cluster-2", Members: 2, ExternalAccessConfiguration: &mdb.ExternalAccessConfiguration{ExternalDomain: &az2Domain}},
	}
	mrs.Spec.Security.Authentication = &mdb.Authentication{Modes: []mdb.AuthMode{util.SCRAM}}

	cnx := mrs.BuildConnectionString("the_user", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://temple-0-0.az1.example.com,"+
		"temple-0-1.az1.example.com,temple-1-0.az2.example.com,temple-1-1.az2.example.com"+
		"/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=temple&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)
}

func TestStatefulSetNameForCluster(t *testing.T) {
	mrs := DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{
		{ClusterName: "cluster-1", Members: 2},
		{ClusterName: "cluster-2", Members: 1},
		{ClusterName: "cluster-3", Members: 3},
	}
	mrs.Spec.Mapping = map[string]int{
		"cluster-1": 0,
		"cluster-2": 1,
		"cluster-3": 2,
	}
	mrs.Spec.Security.Authentication = &mdb.Authentication{Modes: []mdb.AuthMode{util.SCRAM}}

	tests := []struct {
		name          string
		clusterName   string
		expectedIdx   int
		deterministic bool
	}{
		{name: "cluster-1", clusterName: "cluster-1", expectedIdx: 0},
		{name: "cluster-2", clusterName: "cluster-2", expectedIdx: 1},
		{name: "cluster-3", clusterName: "cluster-3", expectedIdx: 2},
		{name: "deterministic", clusterName: "cluster-2", expectedIdx: 1, deterministic: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mrs.StatefulSetNameForCluster(tt.clusterName)
			expected := dns.GetMultiStatefulSetName(mrs.Name, tt.expectedIdx)
			assert.Equal(t, expected, got)

			if tt.deterministic {
				assert.Equal(t, got, mrs.StatefulSetNameForCluster(tt.clusterName))
			}
		})
	}
}

func TestBuildConnectionString_AppDBShape(t *testing.T) {
	mrs := DefaultMultiReplicaSetBuilder().Build()
	mrs.Spec.ClusterSpecList = mdb.ClusterSpecList{
		{ClusterName: "cluster-1", Members: 2},
		{ClusterName: "cluster-2", Members: 1},
		{ClusterName: "cluster-3", Members: 3},
	}
	mrs.Spec.Mapping = map[string]int{
		"cluster-1": 0,
		"cluster-2": 1,
		"cluster-3": 2,
	}

	buildExpected := func(tlsEnabled bool) string {
		hostnames := make([]string, 0)
		for _, spec := range mrs.Spec.ClusterSpecList {
			domain := mrs.Spec.GetExternalDomainForMemberCluster(spec.ClusterName)
			hostnames = append(hostnames, dns.GetMultiClusterProcessHostnames(mrs.Name, mrs.Namespace, mrs.ClusterNum(spec.ClusterName), spec.Members, mrs.Spec.GetClusterDomain(), domain)...)
		}

		ssl := "false"
		if tlsEnabled {
			ssl = "true"
		}

		return "mongodb://" + strings.Join(hostnames, ",") +
			"/?authMechanism=SCRAM-SHA-256&connectTimeoutMS=20000&replicaSet=" + mrs.Name +
			"&serverSelectionTimeoutMS=20000&ssl=" + ssl
	}

	tests := []struct {
		name       string
		tlsEnabled bool
	}{
		{name: "tls disabled", tlsEnabled: false},
		{name: "tls enabled", tlsEnabled: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mrs.Spec.Security.TLSConfig.Enabled = tt.tlsEnabled

			cnx := mrs.BuildConnectionString(util.OpsManagerMongoDBUserName, "the_passwd", "", connectionstring.SchemeMongoDB, map[string]string{"authMechanism": "SCRAM-SHA-256"})
			assert.Equal(t, buildExpected(tt.tlsEnabled), cnx)
		})
	}
}

func TestMongoDBMultiCluster_IsRoleAppDB(t *testing.T) {
	tests := []struct {
		name string
		role string
		want bool
	}{
		{name: "appdb role", role: mdb.RoleAppDB, want: true},
		{name: "no role", role: "", want: false},
		{name: "other role", role: "SomeOtherRole", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mrs := DefaultMultiReplicaSetBuilder().SetRole(tt.role).Build()
			assert.Equal(t, tt.want, mrs.IsRoleAppDB())
		})
	}
}

func TestInitDefaults_AppDBAuthDefaults(t *testing.T) {
	tests := []struct {
		name            string
		role            string
		security        *mdb.Security
		expectedEnabled bool
		expectedModes   []mdb.AuthMode
		expectedIgnore  bool
		expectedCA      string
	}{
		{
			name:            "appdb role enables SCRAM authentication",
			role:            mdb.RoleAppDB,
			expectedEnabled: true,
			expectedModes:   []mdb.AuthMode{util.SCRAM},
			expectedIgnore:  true,
		},
		{
			name: "appdb role overwrites configured modes and preserves TLS",
			role: mdb.RoleAppDB,
			security: &mdb.Security{
				TLSConfig: &mdb.TLSConfig{CA: "my-ca"},
				Authentication: &mdb.Authentication{
					Enabled:            true,
					Modes:              []mdb.AuthMode{mdb.AuthMode("X509")},
					IgnoreUnknownUsers: false,
				},
			},
			expectedEnabled: true,
			expectedModes:   []mdb.AuthMode{util.SCRAM},
			expectedIgnore:  true,
			expectedCA:      "my-ca",
		},
		{
			name: "authentication is not set for non-AppDB role",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := DefaultMultiReplicaSetBuilder().SetRole(tt.role)
			if tt.security != nil {
				builder = builder.SetSecurity(tt.security)
			}
			mrs := builder.Build()

			if tt.expectedModes == nil {
				assert.False(t, mrs.Spec.Security.Authentication.Enabled, "authentication must not be force-enabled for non-AppDB role")
				assert.Empty(t, mrs.Spec.Security.Authentication.Modes)
				return
			}

			assert.True(t, mrs.Spec.Security.Authentication.Enabled)
			assert.Equal(t, tt.expectedModes, mrs.Spec.Security.Authentication.Modes)
			assert.Equal(t, tt.expectedIgnore, mrs.Spec.Security.Authentication.IgnoreUnknownUsers)
			assert.Equal(t, tt.expectedCA, mrs.Spec.Security.TLSConfig.CA)
		})
	}
}

func TestMongoDBMultiCluster_UnmarshalDefaultsAppDBAuth(t *testing.T) {
	raw := []byte(`{
		"apiVersion": "mongodb.com/v1",
		"kind": "MongoDBMultiCluster",
		"metadata": {"name": "x", "namespace": "ns"},
		"spec": {
			"version": "8.0.0",
			"type": "ReplicaSet",
			"role": "AppDB",
			"clusterSpecList": [{"clusterName": "cluster-1", "members": 3}]
		}
	}`)

	var mrs MongoDBMultiCluster
	require.NoError(t, json.Unmarshal(raw, &mrs))

	require.NotNil(t, mrs.Spec.Security)
	require.NotNil(t, mrs.Spec.Security.Authentication, "AppDB role must default authentication when decoded from the API")
	assert.True(t, mrs.Spec.Security.Authentication.Enabled)
	assert.Equal(t, []mdb.AuthMode{util.SCRAM}, mrs.Spec.Security.Authentication.Modes)
	assert.True(t, mrs.Spec.Security.Authentication.IgnoreUnknownUsers)
}

func TestEffectiveInternalConnectivityAnnotations(t *testing.T) {
	internalConnectivity := func(annotations map[string]string) *mdb.InternalConnectivityConfiguration {
		return &mdb.InternalConnectivityConfiguration{Annotations: annotations}
	}

	tests := []struct {
		name        string
		spec        MongoDBMultiSpec
		clusterName string
		expected    map[string]string
	}{
		{
			name:        "nil when nothing is set",
			spec:        MongoDBMultiSpec{ClusterSpecList: defaultTestClusterSpecList()},
			clusterName: "cluster-1",
			expected:    nil,
		},
		{
			name: "top level only",
			spec: MongoDBMultiSpec{
				DbCommonSpec:    mdb.DbCommonSpec{InternalConnectivity: internalConnectivity(map[string]string{"team": "db"})},
				ClusterSpecList: defaultTestClusterSpecList(),
			},
			clusterName: "cluster-1",
			expected:    map[string]string{"team": "db"},
		},
		{
			name: "cluster item only",
			spec: MongoDBMultiSpec{
				ClusterSpecList: mdb.ClusterSpecList{
					{ClusterName: "cluster-1", Members: 3, InternalConnectivity: internalConnectivity(map[string]string{"zone": "a"})},
				},
			},
			clusterName: "cluster-1",
			expected:    map[string]string{"zone": "a"},
		},
		{
			name: "cluster item wins on key conflicts",
			spec: MongoDBMultiSpec{
				DbCommonSpec: mdb.DbCommonSpec{InternalConnectivity: internalConnectivity(map[string]string{"team": "db", "conflict": "top"})},
				ClusterSpecList: mdb.ClusterSpecList{
					{ClusterName: "cluster-1", Members: 3, InternalConnectivity: internalConnectivity(map[string]string{"conflict": "item"})},
				},
			},
			clusterName: "cluster-1",
			expected:    map[string]string{"team": "db", "conflict": "item"},
		},
		{
			name: "different cluster is ignored",
			spec: MongoDBMultiSpec{
				DbCommonSpec: mdb.DbCommonSpec{InternalConnectivity: internalConnectivity(map[string]string{"team": "db"})},
				ClusterSpecList: mdb.ClusterSpecList{
					{ClusterName: "cluster-1", Members: 3, InternalConnectivity: internalConnectivity(map[string]string{"conflict": "item"})},
					{ClusterName: "cluster-2", Members: 1},
				},
			},
			clusterName: "cluster-2",
			expected:    map[string]string{"team": "db"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.spec.EffectiveInternalConnectivityAnnotations(tt.clusterName))
		})
	}
}
