package mdb

import (
	"encoding/json"
	"fmt"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/connectionstring"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

func TestMongoDBUnmarshalJSONInitializesPodSpec(t *testing.T) {
	var mongoDB MongoDB
	assert.NoError(t, json.Unmarshal([]byte(`{}`), &mongoDB))
	assert.NotNil(t, mongoDB.Spec.PodSpec)
}

func TestOpsManagerDeploymentName(t *testing.T) {
	tests := map[string]struct {
		spec MongoDbSpec
		want string
	}{
		"replica set":                   {spec: MongoDbSpec{DbCommonSpec: DbCommonSpec{ResourceType: ReplicaSet}}, want: "my-db"},
		"replica set with override":     {spec: MongoDbSpec{DbCommonSpec: DbCommonSpec{ResourceType: ReplicaSet}, ReplicaSetNameOverride: "rs-override"}, want: "rs-override"},
		"sharded cluster":               {spec: MongoDbSpec{DbCommonSpec: DbCommonSpec{ResourceType: ShardedCluster}}, want: "my-db"},
		"sharded cluster with override": {spec: MongoDbSpec{DbCommonSpec: DbCommonSpec{ResourceType: ShardedCluster}, ShardedClusterSpec: ShardedClusterSpec{ShardedClusterNameOverride: "sc-override"}}, want: "sc-override"},
		"standalone":                    {spec: MongoDbSpec{DbCommonSpec: DbCommonSpec{ResourceType: Standalone}}, want: "my-db-0.my-db-svc.my-ns.svc.cluster.local"},
		"standalone with cluster domain": {
			spec: MongoDbSpec{DbCommonSpec: DbCommonSpec{ResourceType: Standalone, ClusterDomain: "example.internal"}},
			want: "my-db-0.my-db-svc.my-ns.svc.example.internal",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			m := &MongoDB{Spec: tc.spec}
			m.Name, m.Namespace, m.UID = "my-db", "my-ns", "uid-1"
			assert.Equal(t, tc.want, m.OpsManagerDeploymentName())
			assert.Equal(t, "uid-1", m.TelemetryIdentifier())
		})
	}
}

func TestDeploymentTopology(t *testing.T) {
	for _, resourceType := range []ResourceType{ReplicaSet, ShardedCluster, Standalone} {
		for _, topology := range []string{"", ClusterTopologySingleCluster, ClusterTopologyMultiCluster} {
			if resourceType == Standalone && topology == ClusterTopologyMultiCluster {
				continue
			}
			t.Run(fmt.Sprintf("%s/%s", resourceType, topology), func(t *testing.T) {
				deployment := &MongoDB{Spec: MongoDbSpec{
					DbCommonSpec: DbCommonSpec{ResourceType: resourceType},
				}}
				deployment.Spec.Topology = topology
				want := v1.DeploymentTopologySingleCluster
				if topology == ClusterTopologyMultiCluster {
					want = v1.DeploymentTopologyMultiCluster
				}
				assert.Equal(t, want, deployment.DeploymentTopology())
			})
		}
	}
}

func TestStartupParametersToSettingsFile(t *testing.T) {
	tests := []struct {
		name       string
		parameters StartupParameters
		expected   string
		wantError  bool
	}{
		{name: "nil parameters"},
		{name: "empty parameters", parameters: StartupParameters{}},
		{
			name: "sorted settings",
			parameters: StartupParameters{
				"serveStatusPort": "5000",
				"logLevel":        "INFO",
				"operatorMode":    "true",
			},
			expected: "logLevel=INFO\noperatorMode=true\nserveStatusPort=5000\n",
		},
		{
			name:       "empty string value",
			parameters: StartupParameters{"logFile": ""},
			expected:   "logFile=\n",
		},
		{
			name: "single line values need no shell escaping",
			parameters: StartupParameters{
				"mmsApiKeyExec": "cat '/path with spaces/key'",
				"mmsBaseUrl":    "https://example.com/path?a=b,c=d#fragment",
			},
			expected: "mmsApiKeyExec=cat '/path with spaces/key'\nmmsBaseUrl=https://example.com/path?a=b,c=d#fragment\n",
		},
		{name: "empty key", parameters: StartupParameters{"": "do-not-disclose"}, wantError: true},
		{name: "CLI prefix is not a settings name", parameters: StartupParameters{"-mmsApiKey": "do-not-disclose"}, wantError: true},
		{name: "comment key", parameters: StartupParameters{"#logLevel": "do-not-disclose"}, wantError: true},
		{name: "delimiter in key", parameters: StartupParameters{"logLevel=DEBUG": "do-not-disclose"}, wantError: true},
		{name: "line feed in key", parameters: StartupParameters{"logLevel\noperatorMode": "do-not-disclose"}, wantError: true},
		{name: "carriage return in key", parameters: StartupParameters{"logLevel\roperatorMode": "do-not-disclose"}, wantError: true},
		{name: "NUL in key", parameters: StartupParameters{"logLevel\x00": "do-not-disclose"}, wantError: true},
		{name: "leading key whitespace", parameters: StartupParameters{" logLevel": "do-not-disclose"}, wantError: true},
		{name: "trailing key whitespace", parameters: StartupParameters{"logLevel\t": "do-not-disclose"}, wantError: true},
		{name: "line feed in value", parameters: StartupParameters{"logFile": "do-not-disclose\noperatorMode=false"}, wantError: true},
		{name: "carriage return in value", parameters: StartupParameters{"logFile": "do-not-disclose\roperatorMode=false"}, wantError: true},
		{name: "NUL in value", parameters: StartupParameters{"logFile": "do-not-disclose\x00"}, wantError: true},
		{name: "leading value whitespace", parameters: StartupParameters{"logFile": " do-not-disclose"}, wantError: true},
		{name: "trailing value whitespace", parameters: StartupParameters{"logFile": "do-not-disclose\t"}, wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := maps.Clone(tt.parameters)
			content, err := tt.parameters.ToSettingsFile()
			assert.Equal(t, original, tt.parameters)
			if tt.wantError {
				require.Error(t, err)
				assert.Empty(t, content)
				assert.NotContains(t, err.Error(), "do-not-disclose")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, content)
		})
	}
}

func TestDatabaseSecretNamesIncludeResolvedAgentProject(t *testing.T) {
	for _, tc := range []struct {
		name         string
		projectID    string
		statusID     string
		resourceType ResourceType
	}{
		{name: "headless", resourceType: ReplicaSet},
		{name: "initial replica set", projectID: "resolved-project", resourceType: ReplicaSet},
		{name: "standalone", projectID: "resolved-project", resourceType: Standalone},
		{name: "sharded", projectID: "resolved-project", resourceType: ShardedCluster},
		{name: "project migration uses connection not old status", projectID: "resolved-project", statusID: "old-project", resourceType: ReplicaSet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mdb := NewReplicaSetBuilder().Build()
			mdb.Spec.ResourceType = tc.resourceType
			mdb.Status.ProjectId = tc.statusID
			names := mdb.GetSecretsMountedIntoDBPod(tc.projectID)
			if tc.projectID != "" {
				assert.Contains(t, names, "resolved-project-group-secret")
			}
			assert.NotContains(t, names, "-group-secret")
			assert.NotContains(t, names, "old-project-group-secret")
		})
	}
}

func TestEnsureSecurity_WithAllNilValues(t *testing.T) {
	spec := &MongoDbSpec{
		DbCommonSpec: DbCommonSpec{
			Security: nil,
		},
	}

	spec.Security = EnsureSecurity(spec.Security)
	assert.NotNil(t, spec.Security)
	assert.NotNil(t, spec.Security.TLSConfig)
}

func TestEnsureSecurity_WithNilTlsConfig(t *testing.T) {
	spec := &MongoDbSpec{DbCommonSpec: DbCommonSpec{Security: &Security{TLSConfig: nil, Authentication: &Authentication{}}}}
	spec.Security = EnsureSecurity(spec.Security)
	assert.NotNil(t, spec.Security)
	assert.NotNil(t, spec.Security.TLSConfig)
}

func TestEnsureSecurity_EmptySpec(t *testing.T) {
	spec := &MongoDbSpec{}
	spec.Security = EnsureSecurity(spec.Security)
	assert.NotNil(t, spec.Security)
	assert.NotNil(t, spec.Security.TLSConfig)
}

func TestGetAgentAuthentication(t *testing.T) {
	sec := newSecurity()
	sec.Authentication = newAuthentication()
	sec.Authentication.Agents.Mode = "SCRAM"
	assert.Len(t, sec.Authentication.Modes, 0)
	assert.Empty(t, sec.GetAgentMechanism(""))
	assert.Equal(t, "", sec.GetAgentMechanism("MONGODB-X509"))

	sec.Authentication.Enabled = true
	sec.Authentication.Modes = append(sec.Authentication.Modes, util.X509)
	assert.Equal(t, util.X509, sec.GetAgentMechanism("MONGODB-X509"), "if x509 was enabled before, it needs to stay as is")

	sec.Authentication.Modes = append(sec.Authentication.Modes, util.SCRAM)
	assert.Equal(t, util.SCRAM, sec.GetAgentMechanism("SCRAM-SHA-256"), "if scram was enabled, scram will be chosen")

	sec.Authentication.Modes = append(sec.Authentication.Modes, util.SCRAMSHA1)
	assert.Equal(t, util.SCRAM, sec.GetAgentMechanism("SCRAM-SHA-256"), "Adding SCRAM-SHA-1 doesn't change the default")

	sec.Authentication.Agents.Mode = "X509"
	assert.Equal(t, util.X509, sec.GetAgentMechanism("SCRAM-SHA-256"), "transitioning from SCRAM -> X509 is allowed")
}

func TestGetAuthenticationIsEnabledMethods(t *testing.T) {
	tests := []struct {
		name           string
		authentication *Authentication
		expectedX509   bool
		expectedLDAP   bool
		expectedOIDC   bool
	}{
		{
			name:           "Nil authentication",
			authentication: nil,
			expectedX509:   false,
			expectedLDAP:   false,
			expectedOIDC:   false,
		},
		{
			name:           "Empty authentication",
			authentication: newAuthentication(),
			expectedX509:   false,
			expectedLDAP:   false,
			expectedOIDC:   false,
		},
		{
			name: "Empty authentication mode list",
			authentication: &Authentication{
				Enabled: true,
			},
			expectedX509: false,
			expectedLDAP: false,
			expectedOIDC: false,
		},
		{
			name: "Authentication with x509 only",
			authentication: &Authentication{
				Enabled: true,
				Modes:   []AuthMode{util.X509},
			},
			expectedX509: true,
			expectedLDAP: false,
			expectedOIDC: false,
		},
		{
			name: "Authentication with LDAP only",
			authentication: &Authentication{
				Enabled: true,
				Modes:   []AuthMode{util.LDAP},
			},
			expectedX509: false,
			expectedLDAP: true,
			expectedOIDC: false,
		},
		{
			name: "Authentication with OIDC only",
			authentication: &Authentication{
				Enabled: true,
				Modes:   []AuthMode{util.OIDC},
			},
			expectedX509: false,
			expectedLDAP: false,
			expectedOIDC: true,
		},
		{
			name: "Authentication with multiple modes",
			authentication: &Authentication{
				Enabled: true,
				Modes:   []AuthMode{util.X509, util.LDAP, util.OIDC, util.SCRAM},
			},
			expectedX509: true,
			expectedLDAP: true,
			expectedOIDC: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			auth := test.authentication
			assert.Equal(t, test.expectedX509, auth.IsX509Enabled())
			assert.Equal(t, test.expectedLDAP, auth.IsLDAPEnabled())
			assert.Equal(t, test.expectedOIDC, auth.IsOIDCEnabled())
		})
	}
}

func TestMinimumMajorVersion(t *testing.T) {
	mdbSpec := MongoDbSpec{
		DbCommonSpec: DbCommonSpec{
			Version:                     "3.6.0-ent",
			FeatureCompatibilityVersion: nil,
		},
	}

	assert.Equal(t, mdbSpec.MinimumMajorVersion(), uint64(3))

	mdbSpec = MongoDbSpec{
		DbCommonSpec: DbCommonSpec{
			Version:                     "4.0.0-ent",
			FeatureCompatibilityVersion: new("3.6"),
		},
	}

	assert.Equal(t, mdbSpec.MinimumMajorVersion(), uint64(3))

	mdbSpec = MongoDbSpec{
		DbCommonSpec: DbCommonSpec{
			Version:                     "4.0.0",
			FeatureCompatibilityVersion: new("3.6"),
		},
	}

	assert.Equal(t, mdbSpec.MinimumMajorVersion(), uint64(3))
}

func TestMongoDB_ConnectionURL_NotSecure(t *testing.T) {
	rs := NewReplicaSetBuilder().SetMembers(3).Build()

	var cnx string
	cnx = rs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017,test-mdb-2.test-mdb-svc.testNS.svc.cluster.local:27017/"+
		"?connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Connection parameters. The default one is overridden
	cnx = rs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, map[string]string{"connectTimeoutMS": "30000", "readPreference": "secondary"})
	assert.Equal(t, "mongodb://test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017,test-mdb-2.test-mdb-svc.testNS.svc.cluster.local:27017/"+
		"?connectTimeoutMS=30000&readPreference=secondary&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// 2 members, custom cluster name
	rs = NewReplicaSetBuilder().SetName("paymentsDb").SetMembers(2).SetClusterDomain("company.domain.net").Build()
	cnx = rs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://paymentsDb-0.paymentsDb-svc.testNS.svc.company.domain.net:27017,"+
		"paymentsDb-1.paymentsDb-svc.testNS.svc.company.domain.net:27017/?connectTimeoutMS=20000&replicaSet=paymentsDb"+
		"&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Sharded cluster
	sc := NewClusterBuilder().SetName("contractsDb").SetNamespace("ns").Build()
	cnx = sc.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://contractsDb-mongos-0.contractsDb-svc.ns.svc.cluster.local:27017,"+
		"contractsDb-mongos-1.contractsDb-svc.ns.svc.cluster.local:27017/"+
		"?connectTimeoutMS=20000&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Standalone
	st := NewStandaloneBuilder().SetName("foo").Build()
	cnx = st.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://foo-0.foo-svc.testNS.svc.cluster.local:27017/?"+
		"connectTimeoutMS=20000&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)
}

func TestMongoDB_ConnectionURL_Secure(t *testing.T) {
	var cnx string

	// Only tls enabled, no auth
	rs := NewReplicaSetBuilder().SetSecurityTLSEnabled().Build()
	cnx = rs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017,test-mdb-2.test-mdb-svc.testNS.svc.cluster.local:27017/?"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=true",
		cnx)

	// New version of Mongodb -> SCRAM-SHA-256
	rs = NewReplicaSetBuilder().SetMembers(2).SetSecurityTLSEnabled().EnableAuth([]AuthMode{util.SCRAM}).Build()
	cnx = rs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://the_user:the_passwd@test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=true",
		cnx)

	// Old version of Mongodb -> SCRAM-SHA-1. X509 is a second authentication method - user & password are still appended
	rs = NewReplicaSetBuilder().SetMembers(2).SetVersion("3.6.1").EnableAuth([]AuthMode{util.SCRAM, util.X509}).Build()
	cnx = rs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://the_user:the_passwd@test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/?authMechanism=SCRAM-SHA-1&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Explicit SCRAM-SHA-1 mode -> credentials embedded, authMechanism set by builder, authSource is caller's responsibility
	rs = NewReplicaSetBuilder().SetMembers(2).EnableAuth([]AuthMode{util.SCRAMSHA1, util.MONGODBCR}).EnableAgentAuth(util.MONGODBCR).Build()
	cnx = rs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://the_user:the_passwd@test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/?authMechanism=SCRAM-SHA-1&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Explicit SCRAM-SHA-1 mode with SRV scheme
	cnx = rs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDBSRV, nil)
	assert.Equal(t, "mongodb+srv://the_user:the_passwd@test-mdb-svc.testNS.svc.cluster.local/?authMechanism=SCRAM-SHA-1&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Caller-supplied authSource (as updateConnectionStringSecret always does) is added alongside authMechanism
	cnx = rs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, map[string]string{"authSource": "testdb"})
	assert.Equal(t, "mongodb://the_user:the_passwd@test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/?authMechanism=SCRAM-SHA-1&authSource=testdb&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Special symbols in user/password must be encoded
	rs = NewReplicaSetBuilder().SetMembers(2).EnableAuth([]AuthMode{util.SCRAM}).Build()
	cnx = rs.BuildConnectionString("user/@", "pwd#!@", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://user%2F%40:pwd%23%21%40@test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Caller can override any connection parameters, e.g."authMechanism"
	rs = NewReplicaSetBuilder().SetMembers(2).EnableAuth([]AuthMode{util.SCRAM}).Build()
	cnx = rs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, map[string]string{"authMechanism": "SCRAM-SHA-1"})
	assert.Equal(t, "mongodb://the_user:the_passwd@test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/?authMechanism=SCRAM-SHA-1&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// X509 -> no user/password in the url. It's possible to pass user/password in the params though
	rs = NewReplicaSetBuilder().SetMembers(2).EnableAuth([]AuthMode{util.X509}).Build()
	cnx = rs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/?connectTimeoutMS=20000&replicaSet=test-mdb&"+
		"serverSelectionTimeoutMS=20000&ssl=false", cnx)

	// username + password must be provided if scram is enabled
	rs = NewReplicaSetBuilder().SetMembers(2).EnableAuth([]AuthMode{util.SCRAM}).Build()
	cnx = rs.BuildConnectionString("the_user", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	cnx = rs.BuildConnectionString("", "the_password", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	cnx = rs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)
}

func TestMongoDBConnectionURLExternalDomainWithAuth(t *testing.T) {
	externalDomain := "example.com"

	rs := NewReplicaSetBuilder().SetMembers(2).EnableAuth([]AuthMode{util.SCRAM}).ExposedExternally(nil, nil, &externalDomain).Build()
	cnx := rs.BuildConnectionString("the_user", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://test-mdb-0.example.com:27017,"+
		"test-mdb-1.example.com:27017/?authMechanism=SCRAM-SHA-256&authSource=admin&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)
}

func TestMongoDBConnectionURLExternalDomainWithSCRAMSHA1Auth(t *testing.T) {
	externalDomain := "example.com"

	rs := NewReplicaSetBuilder().
		SetMembers(2).
		EnableAuth([]AuthMode{util.SCRAMSHA1, util.MONGODBCR}).
		ExposedExternally(nil, nil, &externalDomain).
		Build()

	// Builder sets authMechanism only; authSource is the caller's responsibility
	cnx := rs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://the_user:the_passwd@test-mdb-0.example.com:27017,"+
		"test-mdb-1.example.com:27017/?authMechanism=SCRAM-SHA-1&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// Caller-supplied authSource (as updateConnectionStringSecret does) is added alongside authMechanism
	cnx = rs.BuildConnectionString("the_user", "the_passwd", "", connectionstring.SchemeMongoDB, map[string]string{"authSource": "testdb"})
	assert.Equal(t, "mongodb://the_user:the_passwd@test-mdb-0.example.com:27017,"+
		"test-mdb-1.example.com:27017/?authMechanism=SCRAM-SHA-1&authSource=testdb&"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)
}

func TestMongoDBConnectionURLMultiClusterSharded(t *testing.T) {
	sc := NewDefaultMultiShardedClusterBuilder().SetName("sharDB").Build()
	cb := &MongoDBConnectionStringBuilder{
		MongoDB: *sc,
		hostnames: []string{
			"sharDB-mongos-0-0-svc.testNS.svc.cluster.local",
			"sharDB-mongos-0-1-svc.testNS.svc.cluster.local",
			"sharDB-mongos-1-0-svc.testNS.svc.cluster.local",
			"sharDB-mongos-1-1-svc.testNS.svc.cluster.local",
			"sharDB-mongos-1-2-svc.testNS.svc.cluster.local",
		},
	}

	cs := cb.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://sharDB-mongos-0-0-svc.testNS.svc.cluster.local,"+
		"sharDB-mongos-0-1-svc.testNS.svc.cluster.local,"+
		"sharDB-mongos-1-0-svc.testNS.svc.cluster.local,sharDB-mongos-1-1-svc.testNS.svc.cluster.local,"+
		"sharDB-mongos-1-2-svc.testNS.svc.cluster.local/?connectTimeoutMS=20000&serverSelectionTimeoutMS=20000&ssl=false", cs)
}

func TestMongoDB_ConnectionURL_WithConnectionStringDatabase(t *testing.T) {
	var cnx string

	// connectionStringDatabase appears in the URI path
	rs := NewReplicaSetBuilder().SetMembers(2).Build()
	cnx = rs.BuildConnectionString("", "", "myapp", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/myapp?"+
		"connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// connectionStringDatabase with SCRAM: authSource still comes from builder fallback, path is connectionStringDatabase
	rs = NewReplicaSetBuilder().SetMembers(2).EnableAuth([]AuthMode{util.SCRAM}).Build()
	cnx = rs.BuildConnectionString("the_user", "the_passwd", "myapp", connectionstring.SchemeMongoDB, nil)
	assert.Equal(t, "mongodb://the_user:the_passwd@test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/myapp?"+
		"authMechanism=SCRAM-SHA-256&authSource=admin&connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)

	// authSource and connectionStringDatabase are independent when authSource is caller-supplied
	cnx = rs.BuildConnectionString("the_user", "the_passwd", "myapp", connectionstring.SchemeMongoDB, map[string]string{"authSource": "authdb"})
	assert.Equal(t, "mongodb://the_user:the_passwd@test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:27017,"+
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:27017/myapp?"+
		"authMechanism=SCRAM-SHA-256&authSource=authdb&connectTimeoutMS=20000&replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false",
		cnx)
}

func TestMongoDB_AddWarningIfNotExists(t *testing.T) {
	resource := &MongoDB{}
	resource.AddWarningIfNotExists("my test warning")
	resource.AddWarningIfNotExists("my test warning")
	resource.AddWarningIfNotExists("my other test warning")
	assert.Equal(t, []status.Warning{"my test warning;", "my other test warning"}, resource.Status.Warnings)
}

func TestMongoDB_IsSecurityTLSConfigEnabled(t *testing.T) {
	rs := NewReplicaSetBuilder().Build()
	tests := []struct {
		name     string
		security *Security
		expected bool
	}{
		{
			name:     "TLS is not enabled when Security is nil",
			security: nil,
			expected: false,
		},
		{
			name:     "TLS is not enabled when TLSConfig is nil",
			security: &Security{},
			expected: false,
		},
		{
			name: "TLS is enabled when CertificatesSecretsPrefix is specified",
			security: &Security{
				CertificatesSecretsPrefix: "prefix",
			},
			expected: true,
		},
		{
			name: "TLS is enabled when TLSConfig fields are specified and CertificatesSecretsPrefix is specified",
			security: &Security{
				CertificatesSecretsPrefix: "prefix",
				TLSConfig: &TLSConfig{
					CA: "issuer-ca",
				},
			},
			expected: true,
		},
		{
			// managedCertificate enables TLS on its own so the feature does not depend
			// on the deprecated tls.enabled field (and it is mutually exclusive with
			// certsSecretPrefix, so it is the only TLS-on signal a managed user has).
			name: "TLS is enabled when ManagedCertificate is set without tls.enabled",
			security: &Security{
				ManagedCertificate: &ManagedCertificate{Server: &CertificateConfig{IssuerRef: &IssuerRef{Name: "my-issuer"}}},
			},
			expected: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rs.Spec.Security = tc.security
			assert.Equal(t, tc.expected, rs.GetSecurity().IsTLSEnabled())
		})
	}
	rs.GetSpec().IsSecurityTLSConfigEnabled()
}

func TestMemberCertificateSecretName(t *testing.T) {
	rs := NewReplicaSetBuilder().SetSecurityTLSEnabled().Build()

	// If nothing is specified, we return <name>-cert
	assert.Equal(t, fmt.Sprintf("%s-cert", rs.Name), rs.GetSecurity().MemberCertificateSecretName(rs.Name))

	// If the top-level prefix is specified, we use it
	rs.Spec.Security.CertificatesSecretsPrefix = "top-level-prefix"
	assert.Equal(t, fmt.Sprintf("top-level-prefix-%s-cert", rs.Name), rs.GetSecurity().MemberCertificateSecretName(rs.Name))

	// Operator-managed certificates get their own name, so enabling the feature on a deployment
	// that already has user-provided certs cannot conflict with user's cert secret.
	rs.Spec.Security.CertificatesSecretsPrefix = ""
	rs.Spec.Security.ManagedCertificate = &ManagedCertificate{}
	assert.Equal(t, fmt.Sprintf("%s-managed-cert", rs.Name), rs.GetSecurity().MemberCertificateSecretName(rs.Name))
}

func TestAgentClientCertificateSecretName(t *testing.T) {
	rs := NewReplicaSetBuilder().SetSecurityTLSEnabled().EnableAuth([]AuthMode{util.X509}).Build()

	// Default is the hardcoded "agent-certs"
	assert.Equal(t, util.AgentSecretName, rs.GetSecurity().AgentClientCertificateSecretName(rs.Name))

	// If the top-level prefix is there, we use it
	rs.Spec.Security.CertificatesSecretsPrefix = "prefix"
	assert.Equal(t, fmt.Sprintf("prefix-%s-%s", rs.Name, util.AgentSecretName), rs.GetSecurity().AgentClientCertificateSecretName(rs.Name))

	// If the name is provided (deprecated) we return it
	rs.GetSecurity().Authentication.Agents.ClientCertificateSecretRefWrap.ClientCertificateSecretRef.Name = "foo"
	assert.Equal(t, "foo", rs.GetSecurity().AgentClientCertificateSecretName(rs.Name))

	// Operator-managed certificates get their own name, so enabling the feature on a deployment
	// that already has user-provided certs cannot conflict with user's cert secret.
	rs.GetSecurity().Authentication.Agents.ClientCertificateSecretRefWrap.ClientCertificateSecretRef.Name = ""
	rs.Spec.Security.CertificatesSecretsPrefix = ""
	rs.Spec.Security.ManagedCertificate = &ManagedCertificate{}
	assert.Equal(t, fmt.Sprintf("%s-managed-%s", rs.Name, util.AgentSecretName), rs.GetSecurity().AgentClientCertificateSecretName(rs.Name))
}

func TestManagedCertificateCARefs(t *testing.T) {
	serverCA := CARef{Name: "server-ca", Kind: "ConfigMap", Key: "ca.crt"}
	serverExtra := CARef{Name: "server-extra", Kind: "Secret", Key: "tls.crt"}
	clientCA := CARef{Name: "client-ca", Kind: "Secret", Key: "ca.crt"}
	clientExtra := CARef{Name: "client-extra", Kind: "ConfigMap", Key: "ca.crt"}

	var nilSecurity *Security
	assert.Empty(t, nilSecurity.ManagedCertificateCARefs())
	assert.Empty(t, (&Security{}).ManagedCertificateCARefs())
	assert.Empty(t, (&Security{ManagedCertificate: &ManagedCertificate{}}).ManagedCertificateCARefs())
	assert.Empty(t, (&Security{ManagedCertificate: &ManagedCertificate{Server: &CertificateConfig{}, Client: &CertificateConfig{}}}).ManagedCertificateCARefs())

	security := &Security{ManagedCertificate: &ManagedCertificate{
		Server: &CertificateConfig{CA: &serverCA, AdditionalTrustedCAs: []CARef{serverExtra}},
		Client: &CertificateConfig{CA: &clientCA, AdditionalTrustedCAs: []CARef{clientExtra}},
	}}
	assert.Equal(t, []CARef{serverCA, serverExtra, clientCA, clientExtra}, security.ManagedCertificateCARefs())

	onlyClient := &Security{ManagedCertificate: &ManagedCertificate{Client: &CertificateConfig{AdditionalTrustedCAs: []CARef{clientExtra}}}}
	assert.Equal(t, []CARef{clientExtra}, onlyClient.ManagedCertificateCARefs())
}

func TestInternalClusterAuthSecretName(t *testing.T) {
	rs := NewReplicaSetBuilder().SetSecurityTLSEnabled().Build()

	// Default is  <resource-name>-clusterfile
	assert.Equal(t, fmt.Sprintf("%s-clusterfile", rs.Name), rs.GetSecurity().InternalClusterAuthSecretName(rs.Name))

	// IF there is a prefix, use it
	rs.Spec.Security.CertificatesSecretsPrefix = "prefix"
	assert.Equal(t, fmt.Sprintf("prefix-%s-clusterfile", rs.Name), rs.GetSecurity().InternalClusterAuthSecretName(rs.Name))

	// Operator-managed certificates get their own name, so enabling the feature on a deployment
	// that already has user-provided certs cannot conflict with user's cert secret.
	rs.Spec.Security.CertificatesSecretsPrefix = ""
	rs.Spec.Security.ManagedCertificate = &ManagedCertificate{}
	assert.Equal(t, fmt.Sprintf("%s-managed-clusterfile", rs.Name), rs.GetSecurity().InternalClusterAuthSecretName(rs.Name))
}

func TestGetTransportSecurity(t *testing.T) {
	someTLS := TransportSecurity("SomeTLS")
	none := TransportSecurity("NONE")
	noneUpper := TransportSecurity("none")

	tests := []struct {
		name    string
		mdbLdap *Ldap
		want    TransportSecurity
	}{
		{
			name: "enabling transport security",
			mdbLdap: &Ldap{
				TransportSecurity: &someTLS,
			},
			want: TransportSecurityTLS,
		},
		{
			name:    "no transport set",
			mdbLdap: &Ldap{},
			want:    TransportSecurityNone,
		},
		{
			name: "none set",
			mdbLdap: &Ldap{
				TransportSecurity: &none,
			},
			want: TransportSecurityNone,
		},
		{
			name: "NONE set",
			mdbLdap: &Ldap{
				TransportSecurity: &noneUpper,
			},
			want: TransportSecurityNone,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, GetTransportSecurity(tt.mdbLdap), "GetTransportSecurity(%v)", tt.mdbLdap)
		})
	}
}

func TestUpdateStatus_SetsProjectId(t *testing.T) {
	m := &MongoDB{}
	m.UpdateStatus(status.PhaseRunning, status.NewProjectIdOption("test-project-id"))
	assert.Equal(t, "test-project-id", m.Status.ProjectId)
}

func TestUpdateStatus_DoesNotSetProjectIdWhenOptionAbsent(t *testing.T) {
	m := &MongoDB{Status: MongoDbStatus{ProjectId: "existing-id"}}
	m.UpdateStatus(status.PhaseRunning)
	assert.Equal(t, "existing-id", m.Status.ProjectId)
}

func TestAdditionalMongodConfigMarshalJSON(t *testing.T) {
	mdb := MongoDB{Spec: MongoDbSpec{DbCommonSpec: DbCommonSpec{Version: "4.2.1"}}}
	mdb.InitDefaults()
	mdb.Spec.AdditionalMongodConfig = &AdditionalMongodConfig{object: map[string]any{"net": map[string]any{"port": "30000"}}}

	marshal, err := json.Marshal(mdb.Spec)
	assert.NoError(t, err)

	unmarshalledSpec := MongoDbSpec{}

	err = json.Unmarshal(marshal, &unmarshalledSpec)
	assert.NoError(t, err)

	expected := mdb.Spec.GetAdditionalMongodConfig().ToMap()
	actual := unmarshalledSpec.AdditionalMongodConfig.ToMap()
	assert.Equal(t, expected, actual)
}

func TestGetReplicaSetName_NoOverride(t *testing.T) {
	mdb := NewReplicaSetBuilder().SetName("my-rs").Build()
	assert.Equal(t, "my-rs", mdb.GetReplicaSetName())
}

func TestGetReplicaSetName_WithOverride(t *testing.T) {
	mdb := NewReplicaSetBuilder().SetName("my-rs").Build()
	mdb.Spec.ReplicaSetNameOverride = "custom-rs-name"
	assert.Equal(t, "custom-rs-name", mdb.GetReplicaSetName())
}

func TestGetReplicaSetName_PanicsForNonReplicaSet(t *testing.T) {
	mdb := NewStandaloneBuilder().SetName("my-standalone").Build()
	assert.Panics(t, func() { mdb.GetReplicaSetName() })
}

func TestGetAgentConfig_ReturnsAgent(t *testing.T) {
	spec := DbCommonSpec{
		Agent: AgentConfig{
			StartupParameters: StartupParameters{"maxLogFileDurationHrs": "24"},
		},
	}
	cfg := spec.GetAgentConfig()
	assert.Equal(t, "24", cfg.StartupParameters["maxLogFileDurationHrs"])
}

func TestGetAgentConfig_Empty(t *testing.T) {
	spec := DbCommonSpec{}
	assert.Equal(t, AgentConfig{}, spec.GetAgentConfig())
}

func TestGetExternalMembers_Nil(t *testing.T) {
	spec := MongoDbSpec{}
	assert.Nil(t, spec.GetExternalMembers())
}

func TestGetExternalMembers_ReturnsList(t *testing.T) {
	spec := MongoDbSpec{
		ExternalMembers: []ExternalMember{
			{ProcessName: "ext-0", Hostname: "ext-0.host:27017", Type: "mongod"},
		},
	}
	members := spec.GetExternalMembers()
	assert.Len(t, members, 1)
	assert.Equal(t, "ext-0", members[0].ProcessName)
}

func TestGetExternalMembersForRS(t *testing.T) {
	spec := MongoDbSpec{
		ExternalMembers: []ExternalMember{
			{ProcessName: "shard0-0", Hostname: "shard0-0.host:27017", Type: "mongod", ReplicaSetName: "shard0"},
			{ProcessName: "shard0-1", Hostname: "shard0-1.host:27017", Type: "mongod", ReplicaSetName: "shard0"},
			{ProcessName: "shard1-0", Hostname: "shard1-0.host:27017", Type: "mongod", ReplicaSetName: "shard1"},
			{ProcessName: "mongos-0", Hostname: "mongos-0.host:27017", Type: "mongos", ReplicaSetName: ""},
		},
	}

	members := spec.GetExternalMembersForRS("shard0")
	assert.Equal(t, 2, len(members))
	assert.Equal(t, "shard0-0", members[0].ProcessName)
	assert.Equal(t, "shard0-1", members[1].ProcessName)

	members = spec.GetExternalMembersForRS("shard1")
	assert.Equal(t, 1, len(members))
	assert.Equal(t, "shard1-0", members[0].ProcessName)

	members = spec.GetExternalMembersForRS("nonexistent")
	assert.Empty(t, members)
}

func TestGetExternalMemberProcessNamesForRS(t *testing.T) {
	spec := MongoDbSpec{
		ExternalMembers: []ExternalMember{
			{ProcessName: "cfg-0", Hostname: "cfg-0.host:27017", Type: "mongod", ReplicaSetName: "config"},
			{ProcessName: "cfg-1", Hostname: "cfg-1.host:27017", Type: "mongod", ReplicaSetName: "config"},
			{ProcessName: "shard0-0", Hostname: "shard0-0.host:27017", Type: "mongod", ReplicaSetName: "shard0"},
			{ProcessName: "mongos-0", Hostname: "mongos-0.host:27017", Type: "mongos", ReplicaSetName: ""},
		},
	}

	names := spec.GetExternalMemberProcessNamesForRS("config")
	assert.Equal(t, []string{"cfg-0", "cfg-1"}, names)

	names = spec.GetExternalMemberProcessNamesForRS("shard0")
	assert.Equal(t, []string{"shard0-0"}, names)

	names = spec.GetExternalMemberProcessNamesForRS("nonexistent")
	assert.Empty(t, names)
}

func TestGetMongosExternalMemberProcessNames(t *testing.T) {
	spec := MongoDbSpec{
		ExternalMembers: []ExternalMember{
			{ProcessName: "mongos-0", Hostname: "mongos-0.host:27017", Type: "mongos"},
			{ProcessName: "mongos-1", Hostname: "mongos-1.host:27017", Type: "mongos"},
			{ProcessName: "shard0-0", Hostname: "shard0-0.host:27017", Type: "mongod", ReplicaSetName: "shard0"},
		},
	}

	names := spec.GetExternalMemberProcessNamesForMongos()
	assert.Equal(t, []string{"mongos-0", "mongos-1"}, names)

	specNoMongos := MongoDbSpec{
		ExternalMembers: []ExternalMember{
			{ProcessName: "shard0-0", Hostname: "shard0-0.host:27017", Type: "mongod", ReplicaSetName: "shard0"},
		},
	}
	assert.Empty(t, specNoMongos.GetExternalMemberProcessNamesForMongos())
}

func TestShardACRsName(t *testing.T) {
	mdb := &MongoDB{}
	mdb.Name = "mdb-sc"

	t.Run("no overrides returns K8s default", func(t *testing.T) {
		mdb.Spec.ShardNameOverrides = nil
		assert.Equal(t, "mdb-sc-0", mdb.ShardACRsName(0))
		assert.Equal(t, "mdb-sc-1", mdb.ShardACRsName(1))
	})

	t.Run("returns ReplicaSetName from override", func(t *testing.T) {
		mdb.Spec.ShardNameOverrides = []ShardNameOverride{
			{ShardName: "mdb-sc-0", ShardId: "vm-id-A", ReplicaSetName: "vm-rs-A"},
			{ShardName: "mdb-sc-1", ShardId: "vm-id-B", ReplicaSetName: "vm-rs-B"},
		}
		assert.Equal(t, "vm-rs-A", mdb.ShardACRsName(0))
		assert.Equal(t, "vm-rs-B", mdb.ShardACRsName(1))
	})

	t.Run("brevity form: ShardName equals _id and rs when ReplicaSetName is not set", func(t *testing.T) {
		mdb.Spec.ShardNameOverrides = []ShardNameOverride{
			{ShardName: "mdb-sc-0"},
			{ShardName: "mdb-sc-1"},
		}
		assert.Equal(t, "mdb-sc-0", mdb.ShardACRsName(0))
		assert.Equal(t, "mdb-sc-1", mdb.ShardACRsName(1))
	})

	t.Run("no matching entry returns K8s default", func(t *testing.T) {
		mdb.Spec.ShardNameOverrides = []ShardNameOverride{
			{ShardName: "mdb-sc-0", ShardId: "vm-id-A", ReplicaSetName: "vm-rs-A"},
		}
		assert.Equal(t, "mdb-sc-1", mdb.ShardACRsName(1))
	})
}

func TestShardACShardId(t *testing.T) {
	mdb := &MongoDB{}
	mdb.Name = "mdb-sc"

	t.Run("no overrides returns K8s default", func(t *testing.T) {
		mdb.Spec.ShardNameOverrides = nil
		assert.Equal(t, "mdb-sc-0", mdb.ShardACShardId(0))
		assert.Equal(t, "mdb-sc-1", mdb.ShardACShardId(1))
	})

	t.Run("returns ShardId from override", func(t *testing.T) {
		mdb.Spec.ShardNameOverrides = []ShardNameOverride{
			{ShardName: "mdb-sc-0", ShardId: "vm-id-A", ReplicaSetName: "vm-rs-A"},
			{ShardName: "mdb-sc-1", ShardId: "vm-id-B", ReplicaSetName: "vm-rs-B"},
		}
		assert.Equal(t, "vm-id-A", mdb.ShardACShardId(0))
		assert.Equal(t, "vm-id-B", mdb.ShardACShardId(1))
	})

	t.Run("brevity form: _id equals rs equals ShardName when neither ShardId nor ReplicaSetName is set", func(t *testing.T) {
		mdb.Spec.ShardNameOverrides = []ShardNameOverride{
			{ShardName: "mdb-sc-0"},
			{ShardName: "mdb-sc-1"},
		}
		assert.Equal(t, "mdb-sc-0", mdb.ShardACShardId(0))
		assert.Equal(t, "mdb-sc-1", mdb.ShardACShardId(1))
	})

	t.Run("no matching entry returns K8s default", func(t *testing.T) {
		mdb.Spec.ShardNameOverrides = []ShardNameOverride{
			{ShardName: "mdb-sc-0", ShardId: "vm-id-A", ReplicaSetName: "vm-rs-A"},
		}
		assert.Equal(t, "mdb-sc-1", mdb.ShardACShardId(1))
	})
}

func TestGetRSHostnamesAndPorts_ReplicaSet_WithExternalDomain(t *testing.T) {
	externalDomain := "example.com"
	rs := NewReplicaSetBuilder().SetMembers(2).ExposedExternally(nil, nil, &externalDomain).Build()

	got := rs.GetRSHostnamesAndPorts()

	assert.Equal(t, []string{
		"test-mdb-0.example.com:27017",
		"test-mdb-1.example.com:27017",
	}, got)
}

func TestGetRSHostnamesAndPorts_ReplicaSet_WithCustomClusterDomain(t *testing.T) {
	rs := NewReplicaSetBuilder().SetMembers(2).SetClusterDomain("company.domain.net").Build()

	got := rs.GetRSHostnamesAndPorts()

	assert.Equal(t, []string{
		"test-mdb-0.test-mdb-svc.testNS.svc.company.domain.net:27017",
		"test-mdb-1.test-mdb-svc.testNS.svc.company.domain.net:27017",
	}, got)
}

func TestGetRSHostnamesAndPorts_ReplicaSet_WithCustomPort(t *testing.T) {
	rs := NewReplicaSetBuilder().SetMembers(2).Build()
	rs.Spec.AdditionalMongodConfig = &AdditionalMongodConfig{object: map[string]any{"net": map[string]any{"port": float64(30000)}}}

	got := rs.GetRSHostnamesAndPorts()

	assert.Equal(t, []string{
		"test-mdb-0.test-mdb-svc.testNS.svc.cluster.local:30000",
		"test-mdb-1.test-mdb-svc.testNS.svc.cluster.local:30000",
	}, got)
}

func TestBuildConnectionString_SRV_WithExternalDomain(t *testing.T) {
	externalDomain := "example.com"
	rs := NewReplicaSetBuilder().SetMembers(2).ExposedExternally(nil, nil, &externalDomain).Build()

	cnx := rs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDBSRV, nil)

	assert.Equal(t, "mongodb+srv://example.com/?connectTimeoutMS=20000&replicaSet=test-mdb&"+
		"serverSelectionTimeoutMS=20000&ssl=false", cnx)
}

func TestBuildConnectionString_SRV_WithoutExternalDomain(t *testing.T) {
	rs := NewReplicaSetBuilder().SetMembers(2).Build()

	cnx := rs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDBSRV, nil)

	assert.Equal(t, "mongodb+srv://test-mdb-svc.testNS.svc.cluster.local/?connectTimeoutMS=20000&"+
		"replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false", cnx)
}

func TestBuildConnectionString_SRV_WithCustomClusterDomain(t *testing.T) {
	rs := NewReplicaSetBuilder().SetMembers(2).SetClusterDomain("company.domain.net").Build()

	cnx := rs.BuildConnectionString("", "", "", connectionstring.SchemeMongoDBSRV, nil)

	assert.Equal(t, "mongodb+srv://test-mdb-svc.testNS.svc.company.domain.net/?connectTimeoutMS=20000&"+
		"replicaSet=test-mdb&serverSelectionTimeoutMS=20000&ssl=false", cnx)
}

func TestGetExternalMembersHostnames_ShardedCluster_NoExternalMembers(t *testing.T) {
	sc := NewClusterBuilder().SetName("contractsDb").SetNamespace("ns").Build()

	got := sc.GetExternalMembersHostnames()
	assert.Empty(t, got)
}

func TestGetExternalMembersHostnames_ShardedCluster_OnlyMongodMembers_ReturnsEmpty(t *testing.T) {
	sc := NewClusterBuilder().SetName("contractsDb").SetNamespace("ns").Build()
	sc.Spec.ExternalMembers = []ExternalMember{
		{ProcessName: "vm-mongod-0", Hostname: "vm-mongod-0.example.com:27018", Type: "mongod"},
		{ProcessName: "vm-untyped", Hostname: "vm-untyped.example.com:27017", Type: ""},
	}

	got := sc.GetExternalMembersHostnames()
	assert.Empty(t, got, "sharded must drop non-mongos entries (mongod and untyped)")
}

func TestGetDownloadBase(t *testing.T) {
	t.Run("returns default when unset", func(t *testing.T) {
		spec := DbCommonSpec{}
		assert.Equal(t, util.DefaultPvcMmsMountPath, spec.GetDownloadBase())
	})

	t.Run("returns configured value when set", func(t *testing.T) {
		spec := DbCommonSpec{DownloadBase: "/custom/download/base"}
		assert.Equal(t, "/custom/download/base", spec.GetDownloadBase())
	})
}

func TestEffectiveExternalAccessConfiguration(t *testing.T) {
	perTier := &ExternalAccessConfiguration{ExternalDomain: new("per-tier.example.com")}
	perCluster := &ExternalAccessConfiguration{ExternalDomain: new("per-cluster.example.com")}
	topLevel := &ExternalAccessConfiguration{ExternalDomain: new("top-level.example.com")}

	// A multi-cluster clusterSpecList entry naming a member cluster.
	mcComponentWithPerCluster := &ShardedClusterComponentSpec{
		ClusterSpecList: ClusterSpecList{
			{ClusterName: "cluster-1", Members: 3, ExternalAccessConfiguration: perCluster},
		},
	}
	// The single-cluster synthesized list shape: legacy cluster name, no external access.
	scComponentBare := &ShardedClusterComponentSpec{
		ClusterSpecList: ClusterSpecList{
			{ClusterName: multicluster.LegacyCentralClusterName, Members: 3},
		},
	}

	tests := []struct {
		name              string
		topology          string
		topLevel          *ExternalAccessConfiguration
		component         *ShardedClusterComponentSpec
		tier              ShardedClusterTier
		memberClusterName string
		expected          *ExternalAccessConfiguration
	}{
		{
			name:              "per-cluster field wins over per-tier and top-level",
			topology:          ClusterTopologyMultiCluster,
			topLevel:          topLevel,
			component:         &ShardedClusterComponentSpec{ExternalAccessConfiguration: perTier, ClusterSpecList: mcComponentWithPerCluster.ClusterSpecList},
			tier:              TierShard,
			memberClusterName: "cluster-1",
			expected:          perCluster,
		},
		{
			name:     "per-tier field is the default for a cluster without its own entry",
			topology: ClusterTopologyMultiCluster,
			topLevel: topLevel,
			component: &ShardedClusterComponentSpec{
				ExternalAccessConfiguration: perTier,
				ClusterSpecList: ClusterSpecList{
					{ClusterName: "cluster-1", Members: 3, ExternalAccessConfiguration: perCluster},
					{ClusterName: "cluster-2", Members: 2},
				},
			},
			tier:              TierShard,
			memberClusterName: "cluster-2",
			expected:          perTier,
		},
		{
			name:              "per-cluster field wins over top-level in multi-cluster",
			topology:          ClusterTopologyMultiCluster,
			topLevel:          topLevel,
			component:         mcComponentWithPerCluster,
			tier:              TierShard,
			memberClusterName: "cluster-1",
			expected:          perCluster,
		},
		{
			name:              "multi-cluster falls back to top-level for shards",
			topology:          ClusterTopologyMultiCluster,
			topLevel:          topLevel,
			component:         &ShardedClusterComponentSpec{},
			tier:              TierShard,
			memberClusterName: "cluster-1",
			expected:          topLevel,
		},
		{
			name:              "multi-cluster falls back to top-level for config servers",
			topology:          ClusterTopologyMultiCluster,
			topLevel:          topLevel,
			component:         &ShardedClusterComponentSpec{},
			tier:              TierConfigSrv,
			memberClusterName: "cluster-1",
			expected:          topLevel,
		},
		{
			name:              "single-cluster mongos honours top-level",
			topology:          ClusterTopologySingleCluster,
			topLevel:          topLevel,
			component:         scComponentBare,
			tier:              TierMongos,
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          topLevel,
		},
		{
			name:              "single-cluster config servers do NOT honour top-level",
			topology:          ClusterTopologySingleCluster,
			topLevel:          topLevel,
			component:         scComponentBare,
			tier:              TierConfigSrv,
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          nil,
		},
		{
			name:              "single-cluster shards do NOT honour top-level",
			topology:          ClusterTopologySingleCluster,
			topLevel:          topLevel,
			component:         scComponentBare,
			tier:              TierShard,
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          nil,
		},
		{
			name:              "single-cluster config servers honour their own per-tier field",
			topology:          ClusterTopologySingleCluster,
			topLevel:          nil,
			component:         &ShardedClusterComponentSpec{ExternalAccessConfiguration: perTier},
			tier:              TierConfigSrv,
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          perTier,
		},
		{
			name:              "single-cluster mongos per-tier field beats top-level",
			topology:          ClusterTopologySingleCluster,
			topLevel:          topLevel,
			component:         &ShardedClusterComponentSpec{ExternalAccessConfiguration: perTier},
			tier:              TierMongos,
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          perTier,
		},
		{
			name:              "nothing configured yields nil",
			topology:          ClusterTopologySingleCluster,
			topLevel:          nil,
			component:         scComponentBare,
			tier:              TierMongos,
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          nil,
		},
		{
			name:              "nil component does not panic",
			topology:          ClusterTopologySingleCluster,
			topLevel:          topLevel,
			component:         nil,
			tier:              TierMongos,
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          topLevel,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := &MongoDbSpec{
				DbCommonSpec: DbCommonSpec{
					Topology:                    tt.topology,
					ExternalAccessConfiguration: tt.topLevel,
				},
			}

			actual := spec.EffectiveExternalAccessConfiguration(tt.component, tt.tier, tt.memberClusterName)
			assert.Equal(t, tt.expected, actual)

			var expectedDomain *string
			if tt.expected != nil {
				expectedDomain = tt.expected.ExternalDomain
			}
			assert.Equal(t, expectedDomain, spec.EffectiveExternalDomain(tt.component, tt.tier, tt.memberClusterName))
		})
	}
}

func TestEffectiveInternalConnectivityAnnotations(t *testing.T) {
	topLevel := &InternalConnectivityConfiguration{Annotations: map[string]string{
		"shared":   "top-level",
		"override": "top-level",
	}}
	perTier := &InternalConnectivityConfiguration{Annotations: map[string]string{
		"tier":     "component",
		"override": "component",
	}}
	perCluster := &InternalConnectivityConfiguration{Annotations: map[string]string{
		"cluster":  "member-cluster",
		"override": "member-cluster",
	}}

	tests := []struct {
		name              string
		topLevel          *InternalConnectivityConfiguration
		component         *ShardedClusterComponentSpec
		memberClusterName string
		expected          map[string]string
	}{
		{
			name:              "nothing configured yields nil",
			topLevel:          nil,
			component:         nil,
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          nil,
		},
		{
			name:              "nothing configured yields nil in multi-cluster",
			topLevel:          nil,
			component:         &ShardedClusterComponentSpec{},
			memberClusterName: "cluster-1",
			expected:          nil,
		},
		{
			name:              "top-level only in single-cluster",
			topLevel:          topLevel,
			component:         &ShardedClusterComponentSpec{},
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          map[string]string{"shared": "top-level", "override": "top-level"},
		},
		{
			name:              "top-level only in multi-cluster",
			topLevel:          topLevel,
			component:         &ShardedClusterComponentSpec{},
			memberClusterName: "cluster-1",
			expected:          map[string]string{"shared": "top-level", "override": "top-level"},
		},
		{
			name:     "component merges over top-level and wins on conflict",
			topLevel: topLevel,
			component: &ShardedClusterComponentSpec{
				InternalConnectivity: perTier,
			},
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          map[string]string{"shared": "top-level", "tier": "component", "override": "component"},
		},
		{
			name:     "clusterSpecList item merges over top-level and component and wins on conflict",
			topLevel: topLevel,
			component: &ShardedClusterComponentSpec{
				InternalConnectivity: perTier,
				ClusterSpecList: ClusterSpecList{
					{ClusterName: "cluster-1", Members: 3, InternalConnectivity: perCluster},
					{ClusterName: "cluster-2", Members: 2},
				},
			},
			memberClusterName: "cluster-1",
			expected: map[string]string{
				"shared":   "top-level",
				"tier":     "component",
				"cluster":  "member-cluster",
				"override": "member-cluster",
			},
		},
		{
			name:     "clusterSpecList item for a different cluster is ignored",
			topLevel: topLevel,
			component: &ShardedClusterComponentSpec{
				InternalConnectivity: perTier,
				ClusterSpecList: ClusterSpecList{
					{ClusterName: "cluster-1", Members: 3, InternalConnectivity: perCluster},
					{ClusterName: "cluster-2", Members: 2},
				},
			},
			memberClusterName: "cluster-2",
			expected:          map[string]string{"shared": "top-level", "tier": "component", "override": "component"},
		},
		{
			name:              "replica set path with nil component honours top-level only",
			topLevel:          topLevel,
			component:         nil,
			memberClusterName: multicluster.LegacyCentralClusterName,
			expected:          map[string]string{"shared": "top-level", "override": "top-level"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := &MongoDbSpec{
				DbCommonSpec: DbCommonSpec{
					InternalConnectivity: tt.topLevel,
				},
			}

			assert.Equal(t, tt.expected, spec.EffectiveInternalConnectivityAnnotations(tt.component, tt.memberClusterName))
		})
	}
}

func TestClusterSpecListGetInternalConnectivityConfigurationForMemberCluster(t *testing.T) {
	cfg := &InternalConnectivityConfiguration{Annotations: map[string]string{"a": "b"}}
	list := ClusterSpecList{
		{ClusterName: "cluster-1", Members: 3, InternalConnectivity: cfg},
		{ClusterName: "cluster-2", Members: 2},
	}

	assert.Equal(t, cfg, list.GetInternalConnectivityConfigurationForMemberCluster("cluster-1"))
	assert.Nil(t, list.GetInternalConnectivityConfigurationForMemberCluster("cluster-2"))
	assert.Nil(t, list.GetInternalConnectivityConfigurationForMemberCluster("unknown"))
}

// TestBuildConnectionString_ShardedClusterPerTierExternalDomain covers a sharded cluster that sets the
// external domain only on spec.mongos.externalAccess: both connection strings are built from the
// mongos tier, so they must honour the per-tier field and not fall back to the internal service FQDN.
func TestBuildConnectionString_ShardedClusterPerTierExternalDomain(t *testing.T) {
	externalDomain := "mongodb.example.com"
	sc := NewClusterBuilder().SetName("contractsDb").SetNamespace("ns").Build()
	sc.Spec.MongosSpec = &ShardedClusterComponentSpec{
		ExternalAccessConfiguration: &ExternalAccessConfiguration{ExternalDomain: &externalDomain},
	}

	assert.Equal(t, "mongodb://contractsDb-mongos-0.mongodb.example.com:27017,"+
		"contractsDb-mongos-1.mongodb.example.com:27017/"+
		"?connectTimeoutMS=20000&serverSelectionTimeoutMS=20000&ssl=false",
		sc.BuildConnectionString("", "", "", connectionstring.SchemeMongoDB, nil))

	assert.Equal(t, "mongodb+srv://mongodb.example.com/"+
		"?connectTimeoutMS=20000&serverSelectionTimeoutMS=20000&ssl=false",
		sc.BuildConnectionString("", "", "", connectionstring.SchemeMongoDBSRV, nil))
}

func TestInitDefaults_AppDBAuthDefaults(t *testing.T) {
	t.Run("nil authentication is defaulted for AppDB role", func(t *testing.T) {
		mdb := MongoDB{
			Spec: MongoDbSpec{
				DbCommonSpec: DbCommonSpec{
					Version:      "8.0.0",
					ResourceType: ReplicaSet,
					Role:         RoleAppDB,
				},
				Members: 3,
			},
		}
		mdb.InitDefaults()

		require.NotNil(t, mdb.Spec.Security)
		require.NotNil(t, mdb.Spec.Security.Authentication)
		assert.True(t, mdb.Spec.Security.Authentication.Enabled)
		assert.Equal(t, []AuthMode{util.SCRAM}, mdb.Spec.Security.Authentication.Modes)
		assert.True(t, mdb.Spec.Security.Authentication.IgnoreUnknownUsers)
	})

	t.Run("wrong modes are overwritten for AppDB role", func(t *testing.T) {
		mdb := MongoDB{
			Spec: MongoDbSpec{
				DbCommonSpec: DbCommonSpec{
					Version: "8.0.0",
					Role:    RoleAppDB,
					Security: &Security{
						TLSConfig: &TLSConfig{CA: "my-ca"},
						Authentication: &Authentication{
							Enabled:            true,
							Modes:              []AuthMode{AuthMode("X509")},
							IgnoreUnknownUsers: false,
						},
					},
				},
				Members: 3,
			},
		}
		mdb.InitDefaults()

		require.NotNil(t, mdb.Spec.Security.Authentication)
		assert.True(t, mdb.Spec.Security.Authentication.Enabled)
		assert.Equal(t, []AuthMode{util.SCRAM}, mdb.Spec.Security.Authentication.Modes)
		assert.True(t, mdb.Spec.Security.Authentication.IgnoreUnknownUsers)
		assert.Equal(t, "my-ca", mdb.Spec.Security.TLSConfig.CA, "TLS config must be preserved")
	})

	t.Run("authentication is not set for non-AppDB role", func(t *testing.T) {
		mdb := MongoDB{
			Spec: MongoDbSpec{
				DbCommonSpec: DbCommonSpec{
					Version:      "8.0.0",
					ResourceType: ReplicaSet,
				},
				Members: 3,
			},
		}
		mdb.InitDefaults()

		require.NotNil(t, mdb.Spec.Security)
		assert.Nil(t, mdb.Spec.Security.Authentication)
	})
}

func TestIsMigratingToManagedCertificate(t *testing.T) {
	legacyTLS := &Security{TLSConfig: &TLSConfig{Enabled: true, CA: "issuer-ca"}}
	legacyPrefix := &Security{CertificatesSecretsPrefix: "prefix"}
	noTLS := &Security{}
	managed := &Security{ManagedCertificate: &ManagedCertificate{}}

	tests := []struct {
		name         string
		lastAchieved *Security
		current      *Security
		expected     bool
	}{
		{name: "tls.enabled to managedCertificate is a migration", lastAchieved: legacyTLS, current: managed, expected: true},
		{name: "certsSecretPrefix to managedCertificate is a migration", lastAchieved: legacyPrefix, current: managed, expected: true},
		{name: "TLS off to managedCertificate is not a migration", lastAchieved: noTLS, current: managed, expected: false},
		{name: "no security block to managedCertificate is not a migration", lastAchieved: nil, current: managed, expected: false},
		{name: "managedCertificate that stays on is not a migration", lastAchieved: managed, current: managed, expected: false},
		{name: "legacy TLS that stays legacy is not a migration", lastAchieved: legacyTLS, current: legacyTLS, expected: false},
		{name: "removing managedCertificate is not a migration to it", lastAchieved: managed, current: nil, expected: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, IsMigratingToManagedCertificate(tc.lastAchieved, tc.current))
		})
	}
}

// The last applied spec arrives as JSON in the lastSuccessfulConfiguration annotation,
// not as a struct, so the fields the migration check reads have to survive that round trip. If one of
// them stops being written or read back, the check would quietly never see a migration.
func TestIsMigratingToManagedCertificate_FieldsSurviveTheLastAppliedSpecAnnotation(t *testing.T) {
	tests := []struct {
		name     string
		security *Security
		expected bool
	}{
		{name: "tls.enabled", security: &Security{TLSConfig: &TLSConfig{Enabled: true}}, expected: true},
		{name: "certsSecretPrefix only", security: &Security{CertificatesSecretsPrefix: "prefix"}, expected: true},
		{name: "TLS off", security: &Security{}, expected: false},
		{name: "managedCertificate", security: &Security{ManagedCertificate: &ManagedCertificate{}}, expected: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rs := NewReplicaSetBuilder().Build()
			rs.Spec.Security = tc.security
			specBytes, err := json.Marshal(rs.Spec)
			require.NoError(t, err)
			rs.Annotations = map[string]string{util.LastAchievedSpec: string(specBytes)}

			lastSpec, err := rs.GetLastSpec()
			require.NoError(t, err)
			require.NotNil(t, lastSpec)

			current := &Security{ManagedCertificate: &ManagedCertificate{}}
			assert.Equal(t, tc.expected, IsMigratingToManagedCertificate(lastSpec.GetSecurity(), current))
		})
	}
}
