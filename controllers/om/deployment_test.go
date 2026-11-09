package om

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/pkg/automationconfig"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
)

func init() {
	logger, _ := zap.NewDevelopment()
	zap.ReplaceGlobals(logger)
}

// First time merge adds the new standalone
// second invocation doesn't add new node as the existing standalone is found (by name) and the data is merged
func TestMergeStandalone(t *testing.T) {
	d := NewDeployment()
	mergeStandalone(d, createStandalone())

	assert.Len(t, d.GetProcesses(), 1)

	d["version"] = 5
	d.GetProcesses()[0]["alias"] = "alias"
	d.GetProcesses()[0]["hostname"] = "foo"
	d.GetProcesses()[0]["authSchemaVersion"] = 10
	d.GetProcesses()[0]["featureCompatibilityVersion"] = "bla"

	mergeStandalone(d, createStandalone())

	assert.Len(t, d.GetProcesses(), 1)

	expected := createStandalone()

	// fields which are not owned by OM-Kube should be left unchanged
	assert.Equal(t, d["version"], 5)
	expected["alias"] = "alias"

	assert.Equal(t, &expected, d.getProcessByName(expected.Name()))
}

// First merge results in just adding the ReplicaSet
// Second merge performs real merge operation
func TestMergeReplicaSet(t *testing.T) {
	d := NewDeployment()
	mergeReplicaSet(d, "fooRs", createReplicaSetProcesses("fooRs"))
	expectedRs := buildRsByProcesses("fooRs", createReplicaSetProcesses("fooRs"))

	assert.Len(t, d.GetProcesses(), 3)
	assert.Len(t, d.GetReplicaSets(), 1)
	assert.Len(t, d.GetReplicaSets()[0].Members(), 3)
	assert.Equal(t, d.GetReplicaSets()[0], expectedRs.Rs)

	// Now the deployment "gets updated" from external - new node is added and one is removed - this should be fixed
	// by merge
	newProcess := NewMongodProcess("foo", "bar", "fake-mongoDBImage", false, &mdbv1.AdditionalMongodConfig{}, &mdbv1.NewStandaloneBuilder().Build().Spec, "", nil, "", architectures.NonStatic)

	d.GetProcesses()[0]["processType"] = ProcessTypeMongos                             // this will be overriden
	d.GetProcesses()[1].EnsureNetConfig()["MaxIncomingConnections"] = 20               // this will be left as-is
	d.GetReplicaSets()[0]["protocolVersion"] = 10                                      // this field will be overriden by Operator
	d.GetReplicaSets()[0].setMembers(d.GetReplicaSets()[0].Members()[0:2])             // "removing" the last node in replicaset
	d.GetReplicaSets()[0].addMember(newProcess, nil, automationconfig.MemberOptions{}) // "adding" some new node
	d.GetReplicaSets()[0].Members()[0]["arbiterOnly"] = true                           // changing data for first node

	mergeReplicaSet(d, "fooRs", createReplicaSetProcesses("fooRs"))

	assert.Len(t, d.GetProcesses(), 3)
	assert.Len(t, d.GetReplicaSets(), 1)

	expectedRs = buildRsByProcesses("fooRs", createReplicaSetProcesses("fooRs"))
	expectedRs.Rs.Members()[0]["arbiterOnly"] = true
	expectedRs.Processes[1].EnsureNetConfig()["MaxIncomingConnections"] = 20

	checkReplicaSet(t, d, expectedRs)
}

// Checking that on scale down the old processes are removed
func TestMergeReplica_ScaleDown(t *testing.T) {
	d := NewDeployment()

	mergeReplicaSet(d, "someRs", createReplicaSetProcesses("someRs"))
	assert.Len(t, d.GetProcesses(), 3)
	assert.Len(t, d.GetReplicaSets()[0].Members(), 3)

	// "scale down"
	scaledDownRsProcesses := createReplicaSetProcesses("someRs")[0:2]
	mergeReplicaSet(d, "someRs", scaledDownRsProcesses)

	assert.Len(t, d.GetProcesses(), 2)
	assert.Len(t, d.GetReplicaSets()[0].Members(), 2)

	// checking that the last member was removed
	rsProcesses := buildRsByProcesses("someRs", createReplicaSetProcesses("someRs")).Processes
	assert.Contains(t, d.GetProcesses(), rsProcesses[0])
	assert.Contains(t, d.GetProcesses(), rsProcesses[1])
	assert.NotContains(t, d.GetProcesses(), rsProcesses[2])
}

// TestMergeReplicaSet_MergeFirstProcess checks that if the replica set is scaled up - then all OM changes to existing
// processes (more precisely - to the first member) are copied to new members
func TestMergeReplicaSet_MergeFirstProcess(t *testing.T) {
	d := NewDeployment()

	mergeReplicaSet(d, "fooRs", createReplicaSetProcesses("fooRs"))
	mergeReplicaSet(d, "anotherRs", createReplicaSetProcesses("anotherRs"))

	// Now the first process (and usually all others in practice) are changed by OM
	d.GetProcesses()[0].EnsureNetConfig()["MaxIncomingConnections"] = 20
	d.GetProcesses()[0]["backupRestoreUrl"] = "http://localhost:7890"
	d.GetProcesses()[0]["logRotate"] = map[string]int{"sizeThresholdMB": 3000, "timeThresholdHrs": 12}
	d.GetProcesses()[0]["kerberos"] = map[string]string{"keytab": "123456"}

	// Now we merged the scaled up RS
	mergeReplicaSet(d, "fooRs", createReplicaSetProcessesCount(5, "fooRs"))

	assert.Len(t, d.GetProcesses(), 8)
	assert.Len(t, d.GetReplicaSets(), 2)

	expectedRs := buildRsByProcesses("fooRs", createReplicaSetProcessesCount(5, "fooRs"))

	// Verifying that the first process was merged with new ones
	for _, i := range []int{0, 3, 4} {
		expectedRs.Processes[i].EnsureNetConfig()["MaxIncomingConnections"] = 20
		expectedRs.Processes[i]["backupRestoreUrl"] = "http://localhost:7890"
		expectedRs.Processes[i]["logRotate"] = map[string]int{"sizeThresholdMB": 3000, "timeThresholdHrs": 12}
		expectedRs.Processes[i]["kerberos"] = map[string]string{"keytab": "123456"}
	}

	// The other replica set must be the same
	checkReplicaSet(t, d, buildRsByProcesses("anotherRs", createReplicaSetProcesses("anotherRs")))
	checkReplicaSet(t, d, expectedRs)
}

func TestConfigureSSL_Deployment(t *testing.T) {
	d := Deployment{}
	d.ConfigureTLS(&mdbv1.Security{TLSConfig: &mdbv1.TLSConfig{Enabled: true}}, util.CAFilePathInContainer, "")
	expectedSSLConfig := map[string]any{
		"CAFilePath": "/mongodb-automation/ca.pem",
	}
	assert.Equal(t, expectedSSLConfig, d["tls"].(map[string]any))

	d.ConfigureTLS(&mdbv1.Security{}, util.CAFilePathInContainer, "")
	assert.Equal(t, d["tls"], map[string]any{"clientCertificateMode": string(automationconfig.ClientCertificateModeOptional)})
}

func TestConfigureTLS_ManagedCertificate(t *testing.T) {
	managed := &mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{}}
	serverCAPath := util.TLSCaMountPath + "/SERVERHASH"
	clientCAPath := util.TLSClusterCaMountPath + "/CLIENTHASH"

	t.Run("hashed server and client CA paths are set", func(t *testing.T) {
		d := Deployment{}
		d.ConfigureTLS(managed, serverCAPath, clientCAPath)
		tlsConfig := d["tls"].(map[string]any)
		assert.Equal(t, "/mongodb-automation/tls/ca/SERVERHASH", tlsConfig["CAFilePath"])
		assert.Equal(t, "/mongodb-automation/tls/clusterca/CLIENTHASH", tlsConfig["clusterCAFilePath"])
	})

	t.Run("no clusterCAFilePath without client certs", func(t *testing.T) {
		d := Deployment{}
		d.ConfigureTLS(managed, serverCAPath, "")
		tlsConfig := d["tls"].(map[string]any)
		assert.Equal(t, serverCAPath, tlsConfig["CAFilePath"])
		assert.NotContains(t, tlsConfig, "clusterCAFilePath")
	})

	t.Run("a new client CA path replaces the previous one", func(t *testing.T) {
		d := Deployment{"tls": map[string]any{"clusterCAFilePath": util.TLSClusterCaMountPath + "/OLDHASH"}}
		d.ConfigureTLS(managed, serverCAPath, clientCAPath)
		assert.Equal(t, clientCAPath, d["tls"].(map[string]any)["clusterCAFilePath"])
	})
}

// TestConfigureTLS_RemovesTheManagedClientCAPath covers a deployment that stops using the
// operator-managed client CA, for example when managedCertificate is removed to go back to legacy
// TLS. The automation config read from Ops Manager still has the path, and it has to go, because
// the pods no longer mount that CA.
func TestConfigureTLS_RemovesTheManagedClientCAPath(t *testing.T) {
	legacy := &mdbv1.Security{TLSConfig: &mdbv1.TLSConfig{Enabled: true, CA: "issuer-ca"}}
	legacyCAPath := util.TLSCaMountPath + "/ca-pem"

	t.Run("the path the operator wrote is removed", func(t *testing.T) {
		d := Deployment{"tls": map[string]any{
			"CAFilePath":            util.TLSCaMountPath + "/SERVERHASH",
			"clusterCAFilePath":     util.TLSClusterCaMountPath + "/CLIENTHASH",
			"clientCertificateMode": "REQUIRE",
		}}
		d.ConfigureTLS(legacy, legacyCAPath, "")
		assert.Equal(t, map[string]any{"CAFilePath": legacyCAPath, "clientCertificateMode": "REQUIRE"}, d["tls"])
	})

	t.Run("a managed deployment that no longer needs client certificates", func(t *testing.T) {
		d := Deployment{"tls": map[string]any{"clusterCAFilePath": util.TLSClusterCaMountPath + "/CLIENTHASH"}}
		d.ConfigureTLS(&mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{}}, util.TLSCaMountPath+"/SERVERHASH", "")
		assert.NotContains(t, d["tls"], "clusterCAFilePath")
	})

	t.Run("a path the operator did not write is kept", func(t *testing.T) {
		d := Deployment{"tls": map[string]any{"clusterCAFilePath": "/etc/custom/client-ca.pem"}}
		d.ConfigureTLS(legacy, legacyCAPath, "")
		assert.Equal(t, "/etc/custom/client-ca.pem", d["tls"].(map[string]any)["clusterCAFilePath"])
	})

	t.Run("a deployment without the path is unchanged", func(t *testing.T) {
		d := Deployment{"tls": map[string]any{"CAFilePath": legacyCAPath}}
		d.ConfigureTLS(legacy, legacyCAPath, "")
		assert.Equal(t, map[string]any{"CAFilePath": legacyCAPath}, d["tls"])
	})
}

// TestMergeDeployment_BigReplicaset ensures that adding a big replica set (> 7 members) works correctly and no more than
// 7 voting members are added
func TestMergeDeployment_BigReplicaset(t *testing.T) {
	omDeployment := NewDeployment()
	rs := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(8, "my-rs"))
	checkNumberOfVotingMembers(t, rs, 8, 8)

	omDeployment.MergeReplicaSet(rs, nil, nil, nil, zap.S())
	checkNumberOfVotingMembers(t, rs, 7, 8)

	// Now OM user "has changed" votes for some of the members - this must stay the same after merge
	omDeployment.GetReplicaSets()[0].Members()[2].setVotes(0).setPriority(0)
	omDeployment.GetReplicaSets()[0].Members()[4].setVotes(0).setPriority(0)

	omDeployment.MergeReplicaSet(rs, nil, nil, nil, zap.S())
	checkNumberOfVotingMembers(t, rs, 5, 8)

	// Now operator scales up by one - the "OM votes" should not suffer, but total number of votes will increase by one
	rsToMerge := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(9, "my-rs"))
	rsToMerge.Rs.Members()[2].setVotes(0).setPriority(0)
	rsToMerge.Rs.Members()[4].setVotes(0).setPriority(0)
	rsToMerge.Rs.Members()[7].setVotes(0).setPriority(0)
	omDeployment.MergeReplicaSet(rsToMerge, nil, nil, nil, zap.S())
	checkNumberOfVotingMembers(t, rs, 6, 9)

	// Now operator scales up by two - the "OM votes" should not suffer, but total number of votes will increase by one
	// only as 7 is the upper limit
	rsToMerge = buildRsByProcesses("my-rs", createReplicaSetProcessesCount(11, "my-rs"))
	rsToMerge.Rs.Members()[2].setVotes(0).setPriority(0)
	rsToMerge.Rs.Members()[4].setVotes(0).setPriority(0)

	omDeployment.MergeReplicaSet(rsToMerge, nil, nil, nil, zap.S())
	checkNumberOfVotingMembers(t, rs, 7, 11)
	assert.Equal(t, 0, omDeployment.GetReplicaSets()[0].Members()[2].Votes())
	assert.Equal(t, 0, omDeployment.GetReplicaSets()[0].Members()[4].Votes())
	assert.Equal(t, float32(0), omDeployment.GetReplicaSets()[0].Members()[2].Priority())
	assert.Equal(t, float32(0), omDeployment.GetReplicaSets()[0].Members()[4].Priority())
}

func TestGetAllProcessNames_MergedReplicaSetsAndShardedClusters(t *testing.T) {
	d := NewDeployment()
	rs0 := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(3, "my-rs"))

	d.MergeReplicaSet(rs0, nil, nil, nil, zap.S())
	assert.Equal(t, []string{"my-rs-0", "my-rs-1", "my-rs-2"}, d.GetAllProcessNames())

	rs1 := buildRsByProcesses("another-rs", createReplicaSetProcessesCount(5, "another-rs"))
	d.MergeReplicaSet(rs1, nil, nil, nil, zap.S())

	assert.Equal(
		t,
		[]string{
			"my-rs-0", "my-rs-1", "my-rs-2",
			"another-rs-0", "another-rs-1", "another-rs-2", "another-rs-3", "another-rs-4",
		},
		d.GetAllProcessNames())

	configRs := createConfigSrvRs("configSrv", false)

	mergeOpts := DeploymentShardedClusterMergeOptions{
		Name:            "cluster",
		MongosProcesses: createMongosProcesses(3, "pretty", ""),
		ConfigServerRs:  configRs,
		Shards:          createShards("myShard"),
		Finalizing:      false,
	}
	_, err := d.MergeShardedCluster(mergeOpts)
	assert.NoError(t, err)

	assert.Equal(
		t,
		[]string{
			"my-rs-0", "my-rs-1", "my-rs-2",
			"another-rs-0", "another-rs-1", "another-rs-2", "another-rs-3", "another-rs-4",
			"pretty0", "pretty1", "pretty2",
			"configSrv-0", "configSrv-1", "configSrv-2",
			"myShard-0-0", "myShard-0-1", "myShard-0-2",
			"myShard-1-0", "myShard-1-1", "myShard-1-2",
			"myShard-2-0", "myShard-2-1", "myShard-2-2",
		},
		d.GetAllProcessNames())
}

func TestGetAllProcessNames_MergedShardedClusters(t *testing.T) {
	d := NewDeployment()

	configRs := createConfigSrvRs("configSrv", false)
	mergeOpts := DeploymentShardedClusterMergeOptions{
		Name:            "cluster",
		MongosProcesses: createMongosProcesses(3, "pretty", ""),
		ConfigServerRs:  configRs,
		Shards:          createShards("myShard"),
		Finalizing:      false,
	}
	_, err := d.MergeShardedCluster(mergeOpts)
	assert.NoError(t, err)
	assert.Equal(
		t,
		[]string{
			"pretty0", "pretty1", "pretty2",
			"configSrv-0", "configSrv-1", "configSrv-2",
			"myShard-0-0", "myShard-0-1", "myShard-0-2",
			"myShard-1-0", "myShard-1-1", "myShard-1-2",
			"myShard-2-0", "myShard-2-1", "myShard-2-2",
		},
		d.GetAllProcessNames(),
	)

	mergeOpts = DeploymentShardedClusterMergeOptions{
		Name:            "anotherCluster",
		MongosProcesses: createMongosProcesses(3, "anotherMongos", ""),
		ConfigServerRs:  configRs,
		Shards:          createShards("anotherClusterSh"),
		Finalizing:      false,
	}
	_, err = d.MergeShardedCluster(mergeOpts)
	assert.NoError(t, err)
	assert.Equal(
		t,
		[]string{
			"pretty0", "pretty1", "pretty2",
			"configSrv-0", "configSrv-1", "configSrv-2",
			"myShard-0-0", "myShard-0-1", "myShard-0-2",
			"myShard-1-0", "myShard-1-1", "myShard-1-2",
			"myShard-2-0", "myShard-2-1", "myShard-2-2",
			"anotherMongos0", "anotherMongos1", "anotherMongos2",
			"anotherClusterSh-0-0", "anotherClusterSh-0-1", "anotherClusterSh-0-2",
			"anotherClusterSh-1-0", "anotherClusterSh-1-1", "anotherClusterSh-1-2",
			"anotherClusterSh-2-0", "anotherClusterSh-2-1", "anotherClusterSh-2-2",
		},
		d.GetAllProcessNames(),
	)
}

func TestDeploymentCountIsCorrect(t *testing.T) {
	d := NewDeployment()

	rs0 := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(3, "my-rs"))
	d.MergeReplicaSet(rs0, nil, nil, nil, zap.S())

	excessProcesses := d.GetNumberOfExcessProcesses("my-rs", nil)
	// There's only one resource in this deployment
	assert.Equal(t, 0, excessProcesses)

	rs1 := buildRsByProcesses("my-rs-second", createReplicaSetProcessesCount(3, "my-rs-second"))
	d.MergeReplicaSet(rs1, nil, nil, nil, zap.S())
	excessProcesses = d.GetNumberOfExcessProcesses("my-rs", nil)

	// another replica set was added to the deployment. 3 processes do not belong to this one
	assert.Equal(t, 3, excessProcesses)

	configRs := createConfigSrvRs("config", false)

	mergeOpts := DeploymentShardedClusterMergeOptions{
		Name:            "sc001",
		MongosProcesses: createMongosProcesses(3, "mongos", ""),
		ConfigServerRs:  configRs,
		Shards:          createShards("sc001"),
		Finalizing:      false,
	}

	_, err := d.MergeShardedCluster(mergeOpts)
	assert.NoError(t, err)
	excessProcesses = d.GetNumberOfExcessProcesses("my-rs", nil)

	// a Sharded Cluster was added, plenty of processes do not belong to "my-rs" anymore
	assert.Equal(t, 18, excessProcesses)

	// This unknown process does not belong in here
	excessProcesses = d.GetNumberOfExcessProcesses("some-unknown-name", nil)

	// a Sharded Cluster was added, plenty of processes do not belong to "my-rs" anymore
	assert.Equal(t, 21, excessProcesses)

	excessProcesses = d.GetNumberOfExcessProcesses("sc001", nil)
	// There are 6 processes that do not belong to the sc001 sharded cluster
	assert.Equal(t, 6, excessProcesses)
}

func TestGetNumberOfExcessProcesses_ShardedClusterScaleDown(t *testing.T) {
	d := NewDeployment()
	configRs := createConfigSrvRs("config", false)

	mergeOpts := DeploymentShardedClusterMergeOptions{
		Name:            "sc001",
		MongosProcesses: createMongosProcesses(3, "mongos", ""),
		ConfigServerRs:  configRs,
		Shards:          createShards("sc001"),
		Finalizing:      false,
	}

	_, err := d.MergeShardedCluster(mergeOpts)
	assert.NoError(t, err)
	assert.Len(t, d.getShardedClusterByName("sc001").Shards(), 3)
	assert.Len(t, d.GetReplicaSets(), 4)
	assert.Equal(t, 0, d.GetNumberOfExcessProcesses("sc001", nil))

	// Now we are "scaling down" the sharded cluster - so junk replica sets will appear - this is still ok
	twoShards := createShards("sc001")[0:2]

	mergeOpts = DeploymentShardedClusterMergeOptions{
		Name:            "sc001",
		MongosProcesses: createMongosProcesses(3, "mongos", ""),
		ConfigServerRs:  configRs,
		Shards:          twoShards,
		Finalizing:      false,
	}

	_, err = d.MergeShardedCluster(mergeOpts)
	assert.NoError(t, err)
	assert.Len(t, d.getShardedClusterByName("sc001").Shards(), 2)
	assert.Len(t, d.GetReplicaSets(), 4)

	assert.Equal(t, 0, d.GetNumberOfExcessProcesses("sc001", nil))
}

// TestGetNumberOfExcessProcesses_ACNameDiffersFromK8sName verifies that scale down works the same
// with shardedClusterNameOverride, where the AC cluster name intentionally differs from the K8s
// resource name. Junk replica sets are recognised through the draining list, names play no role.
func TestGetNumberOfExcessProcesses_ACNameDiffersFromK8sName(t *testing.T) {
	d := NewDeployment()
	configRs := createConfigSrvRs("ac-config", false)

	// Initial: cluster named "ac-mongos", two shards with K8s prefix "sc-overrides".
	twoShards := createSpecificNumberOfShards(2, "sc-overrides")
	_, err := d.MergeShardedCluster(DeploymentShardedClusterMergeOptions{
		Name:            "ac-mongos",
		MongosProcesses: createMongosProcesses(1, "sc-overrides-mongos", "ac-mongos"),
		ConfigServerRs:  configRs,
		Shards:          twoShards,
		Finalizing:      false,
	})
	assert.NoError(t, err)
	assert.Equal(t, 0, d.GetNumberOfExcessProcesses("ac-mongos", nil))

	// Scale down to 1 shard: "sc-overrides-1" is removed from the sharding section
	// but its RS lingers in the deployment (phase 1 of scale-down).
	oneShards := twoShards[0:1]
	_, err = d.MergeShardedCluster(DeploymentShardedClusterMergeOptions{
		Name:            "ac-mongos",
		MongosProcesses: createMongosProcesses(1, "sc-overrides-mongos", "ac-mongos"),
		ConfigServerRs:  configRs,
		Shards:          oneShards,
		Finalizing:      false,
	})
	assert.NoError(t, err)
	assert.Len(t, d.getShardedClusterByName("ac-mongos").Shards(), 1)
	// The junk RS is still present in the deployment.
	assert.Len(t, d.GetReplicaSets(), 3)

	// The junk RS is recognised through the draining list, exactly as without an override.
	assert.Equal(t, []string{"sc-overrides-1"}, d.getShardedClusterByName("ac-mongos").draining())
	assert.Equal(t, 0, d.GetNumberOfExcessProcesses("ac-mongos", nil))
}

func TestProcessBelongsToReplicaSet(t *testing.T) {
	d := NewDeployment()
	rs0 := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(3, "my-rs"))
	d.MergeReplicaSet(rs0, nil, nil, nil, zap.S())

	assert.True(t, d.ProcessBelongsToResource("my-rs-0", "my-rs"))
	assert.True(t, d.ProcessBelongsToResource("my-rs-1", "my-rs"))
	assert.True(t, d.ProcessBelongsToResource("my-rs-2", "my-rs"))

	// Process does not belong if resource does not exist
	assert.False(t, d.ProcessBelongsToResource("unknown-0", "unknown"))
}

func TestProcessBelongsToShardedCluster(t *testing.T) {
	d := NewDeployment()
	configRs := createConfigSrvRs("config", false)
	mergeOpts := DeploymentShardedClusterMergeOptions{
		Name:            "sh001",
		MongosProcesses: createMongosProcesses(3, "mongos", ""),
		ConfigServerRs:  configRs,
		Shards:          createShards("shards"),
		Finalizing:      false,
	}

	_, err := d.MergeShardedCluster(mergeOpts)
	assert.NoError(t, err)

	// Config Servers
	assert.True(t, d.ProcessBelongsToResource("config-0", "sh001"))
	assert.True(t, d.ProcessBelongsToResource("config-1", "sh001"))
	assert.True(t, d.ProcessBelongsToResource("config-2", "sh001"))

	// Does not belong!
	assert.False(t, d.ProcessBelongsToResource("config-3", "sh001"))

	// Mongos
	assert.True(t, d.ProcessBelongsToResource("mongos0", "sh001"))
	assert.True(t, d.ProcessBelongsToResource("mongos1", "sh001"))
	assert.True(t, d.ProcessBelongsToResource("mongos2", "sh001"))
	// Does not belong!
	assert.False(t, d.ProcessBelongsToResource("mongos3", "sh001"))

	// Shard members
	assert.True(t, d.ProcessBelongsToResource("shards-0-0", "sh001"))
	assert.True(t, d.ProcessBelongsToResource("shards-0-1", "sh001"))
	assert.True(t, d.ProcessBelongsToResource("shards-0-2", "sh001"))

	// Does not belong!
	assert.False(t, d.ProcessBelongsToResource("shards-0-3", "sh001"))
	// Shard members
	assert.True(t, d.ProcessBelongsToResource("shards-1-0", "sh001"))
	assert.True(t, d.ProcessBelongsToResource("shards-1-1", "sh001"))
	assert.True(t, d.ProcessBelongsToResource("shards-1-2", "sh001"))

	// Does not belong!
	assert.False(t, d.ProcessBelongsToResource("shards-1-3", "sh001"))
	// Shard members
	assert.True(t, d.ProcessBelongsToResource("shards-2-0", "sh001"))
	assert.True(t, d.ProcessBelongsToResource("shards-2-1", "sh001"))
	assert.True(t, d.ProcessBelongsToResource("shards-2-2", "sh001"))

	// Does not belong!
	assert.False(t, d.ProcessBelongsToResource("shards-2-3", "sh001"))
}

func TestDeploymentMinimumMajorVersion(t *testing.T) {
	d0 := NewDeployment()
	rs0Processes := createReplicaSetProcessesCount(3, "my-rs")
	rs0 := buildRsByProcesses("my-rs", rs0Processes)
	d0.MergeReplicaSet(rs0, nil, nil, nil, zap.S())

	assert.Equal(t, uint64(3), d0.MinimumMajorVersion())

	d1 := NewDeployment()
	rs1Processes := createReplicaSetProcessesCount(3, "my-rs")
	rs1Processes[0]["featureCompatibilityVersion"] = "2.4"
	rs1 := buildRsByProcesses("my-rs", rs1Processes)
	d1.MergeReplicaSet(rs1, nil, nil, nil, zap.S())

	assert.Equal(t, uint64(2), d1.MinimumMajorVersion())

	d2 := NewDeployment()
	rs2Processes := createReplicaSetProcessesCountEnt(3, "my-rs")
	rs2 := buildRsByProcesses("my-rs", rs2Processes)
	d2.MergeReplicaSet(rs2, nil, nil, nil, zap.S())

	assert.Equal(t, uint64(3), d2.MinimumMajorVersion())
}

// TestConfiguringTlsProcessFromOpsManager ensures that if OM sends 'tls' fields for processes and deployments -
// they are moved to 'ssl'
func TestConfiguringTlsProcessFromOpsManager(t *testing.T) {
	data, err := os.ReadFile("testdata/deployment_tls.json")
	assert.NoError(t, err)
	deployment, err := BuildDeploymentFromBytes(data)
	assert.NoError(t, err)

	assert.Contains(t, deployment, "tls")

	for _, p := range deployment.GetProcesses() {
		assert.Contains(t, p.EnsureNetConfig(), "tls")
	}
}

func TestConfigureMonitoring(t *testing.T) {
	d := NewDeployment()

	rs0 := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(3, "my-rs"))
	d.MergeReplicaSet(rs0, nil, nil, nil, zap.S())
	d.ConfigureMonitoring(zap.S(), false, util.CAFilePathInContainer)

	expectedMonitoringVersions := []any{
		map[string]any{"hostname": "my-rs-0.some.host", "name": MonitoringAgentDefaultVersion},
		map[string]any{"hostname": "my-rs-1.some.host", "name": MonitoringAgentDefaultVersion},
		map[string]any{"hostname": "my-rs-2.some.host", "name": MonitoringAgentDefaultVersion},
	}
	assert.Equal(t, expectedMonitoringVersions, d.getMonitoringVersions())

	// adding again - nothing changes
	d.ConfigureMonitoring(zap.S(), false, util.CAFilePathInContainer)
	assert.Equal(t, expectedMonitoringVersions, d.getMonitoringVersions())
}

func TestConfigureMonitoringTls(t *testing.T) {
	d := NewDeployment()

	rs0 := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(3, "my-rs"))
	d.MergeReplicaSet(rs0, nil, nil, nil, zap.S())
	d.ConfigureMonitoring(zap.S(), true, util.CAFilePathInContainer)

	expectedAdditionalParams := map[string]string{
		"useSslForAllConnections":      "true",
		"sslTrustedServerCertificates": util.CAFilePathInContainer,
	}

	expectedMonitoringVersions := []any{
		map[string]any{"hostname": "my-rs-0.some.host", "name": MonitoringAgentDefaultVersion, "additionalParams": expectedAdditionalParams},
		map[string]any{"hostname": "my-rs-1.some.host", "name": MonitoringAgentDefaultVersion, "additionalParams": expectedAdditionalParams},
		map[string]any{"hostname": "my-rs-2.some.host", "name": MonitoringAgentDefaultVersion, "additionalParams": expectedAdditionalParams},
	}
	assert.Equal(t, expectedMonitoringVersions, d.getMonitoringVersions())

	// adding again - nothing changes
	d.ConfigureMonitoring(zap.S(), true, util.CAFilePathInContainer)
	assert.Equal(t, expectedMonitoringVersions, d.getMonitoringVersions())
}

func TestConfigureMonitoringTLSDisable(t *testing.T) {
	d := NewDeployment()

	rs0 := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(3, "my-rs"))
	d.MergeReplicaSet(rs0, nil, nil, nil, zap.S())
	d.ConfigureMonitoring(zap.S(), true, util.CAFilePathInContainer)

	// verify TLS is present in additionalParams
	expectedAdditionalParams := map[string]string{
		"useSslForAllConnections":      "true",
		"sslTrustedServerCertificates": util.CAFilePathInContainer,
	}
	expectedMonitoringVersionsWithTls := []any{
		map[string]any{"hostname": "my-rs-0.some.host", "name": MonitoringAgentDefaultVersion, "additionalParams": expectedAdditionalParams},
		map[string]any{"hostname": "my-rs-1.some.host", "name": MonitoringAgentDefaultVersion, "additionalParams": expectedAdditionalParams},
		map[string]any{"hostname": "my-rs-2.some.host", "name": MonitoringAgentDefaultVersion, "additionalParams": expectedAdditionalParams},
	}
	assert.Equal(t, expectedMonitoringVersionsWithTls, d.getMonitoringVersions())

	// disabling TLS should clear additionalParams (CLOUDP-351614)
	d.ConfigureMonitoring(zap.S(), false, util.CAFilePathInContainer)
	expectedMonitoringVersionsWithoutTls := []any{
		map[string]any{"hostname": "my-rs-0.some.host", "name": MonitoringAgentDefaultVersion},
		map[string]any{"hostname": "my-rs-1.some.host", "name": MonitoringAgentDefaultVersion},
		map[string]any{"hostname": "my-rs-2.some.host", "name": MonitoringAgentDefaultVersion},
	}
	assert.Equal(t, expectedMonitoringVersionsWithoutTls, d.getMonitoringVersions())
}

func TestConfigureBackup(t *testing.T) {
	d := NewDeployment()

	rs0 := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(3, "my-rs"))
	d.MergeReplicaSet(rs0, nil, nil, nil, zap.S())
	d.ConfigureBackup(zap.S())

	expectedBackupVersions := []any{
		map[string]any{"hostname": "my-rs-0.some.host", "name": BackupAgentDefaultVersion},
		map[string]any{"hostname": "my-rs-1.some.host", "name": BackupAgentDefaultVersion},
		map[string]any{"hostname": "my-rs-2.some.host", "name": BackupAgentDefaultVersion},
	}
	assert.Equal(t, expectedBackupVersions, d.getBackupVersions())

	// adding again - nothing changes
	d.ConfigureBackup(zap.S())
	assert.Equal(t, expectedBackupVersions, d.getBackupVersions())
}

// ************************   Methods for checking deployment units

func checkShardedCluster(t *testing.T, d Deployment, expectedCluster ShardedCluster, replicaSetWithProcesses []ReplicaSetWithProcesses) {
	checkShardedClusterCheckExtraReplicaSets(t, d, expectedCluster, replicaSetWithProcesses, true)
}

func checkShardedClusterCheckExtraReplicaSets(t *testing.T, d Deployment, expectedCluster ShardedCluster,
	expectedReplicaSets []ReplicaSetWithProcesses, checkExtraReplicaSets bool,
) {
	cluster := d.getShardedClusterByName(expectedCluster.Name())

	require.NotNil(t, cluster)

	assert.Equal(t, expectedCluster, *cluster)

	checkReplicaSets(t, d, expectedReplicaSets, checkExtraReplicaSets)

	if checkExtraReplicaSets {
		// checking that no previous replica sets are left. For this we take the name of first shard and remove the last digit
		firstShardName := expectedReplicaSets[0].Rs.Name()
		i := 0
		for _, r := range d.GetReplicaSets() {
			if strings.HasPrefix(r.Name(), firstShardName[0:len(firstShardName)-1]) {
				i++
			}
		}
		assert.Equal(t, len(expectedReplicaSets), i)
	}
}

func checkReplicaSets(t *testing.T, d Deployment, replicaSetWithProcesses []ReplicaSetWithProcesses, checkExtraProcesses bool) {
	for _, r := range replicaSetWithProcesses {
		if checkExtraProcesses {
			checkReplicaSet(t, d, r)
		} else {
			checkReplicaSetCheckExtraProcesses(t, d, r, false)
		}
	}
}

func checkReplicaSetCheckExtraProcesses(t *testing.T, d Deployment, expectedRs ReplicaSetWithProcesses, checkExtraProcesses bool) {
	rs := d.getReplicaSetByName(expectedRs.Rs.Name())

	require.NotNil(t, rs)

	assert.Equal(t, expectedRs.Rs, *rs)
	rsPrefix := expectedRs.Rs.Name()

	found := 0
	totalMongods := 0
	for _, p := range d.GetProcesses() {
		for i, e := range expectedRs.Processes {
			if p.ProcessType() == ProcessTypeMongod && p.Name() == e.Name() {
				assert.Equal(t, e, p, "Process %d (%s) doesn't match! \nExpected: %v, \nReal: %v", i, p.Name(), e.json(), p.json())
				found++
			}
		}
		if p.ProcessType() == ProcessTypeMongod && strings.HasPrefix(p.Name(), rsPrefix) {
			totalMongods++
		}
	}
	assert.Equalf(t, len(expectedRs.Processes), found, "Not all  %s replicaSet processes are found!", expectedRs.Rs.Name())
	if checkExtraProcesses {
		assert.Equalf(t, len(expectedRs.Processes), totalMongods, "Some excessive mongod processes are found for %s replicaSet!", expectedRs.Rs.Name())
	}
}

func checkReplicaSet(t *testing.T, d Deployment, expectedRs ReplicaSetWithProcesses) {
	checkReplicaSetCheckExtraProcesses(t, d, expectedRs, true)
}

func checkProcess(t *testing.T, d Deployment, expectedProcess Process) {
	assert.NotNil(t, d.getProcessByName(expectedProcess.Name()))

	for _, p := range d.GetProcesses() {
		if p.Name() == expectedProcess.Name() {
			assert.Equal(t, expectedProcess, p)
			break
		}
	}
}

func checkMongoSProcesses(t *testing.T, allProcesses []Process, expectedMongosProcesses []Process) {
	found := 0
	totalMongoses := 0

	mongosPrefix := expectedMongosProcesses[0].Name()[0 : len(expectedMongosProcesses[0].Name())-1]

	for _, p := range allProcesses {
		for _, e := range expectedMongosProcesses {
			if p.ProcessType() == ProcessTypeMongos && p.Name() == e.Name() {
				assert.Equal(t, e, p, "Actual: %v\n, Expected: %v", p.json(), e.json())
				found++
			}
		}
		if p.ProcessType() == ProcessTypeMongos && strings.HasPrefix(p.Name(), mongosPrefix) {
			totalMongoses++
		}
	}
	assert.Equal(t, len(expectedMongosProcesses), found, "Not all mongos processes are found!")
	assert.Equal(t, len(expectedMongosProcesses), totalMongoses, "Some excessive mongos processes are found!")
}

func checkShardedClusterRemoved(t *testing.T, d Deployment, sc ShardedCluster, configRs ReplicaSetWithProcesses, shards []ReplicaSetWithProcesses) {
	assert.Nil(t, d.getShardedClusterByName(sc.Name()))

	checkReplicaSetRemoved(t, d, configRs)

	for _, s := range shards {
		checkReplicaSetRemoved(t, d, s)
	}

	assert.Len(t, d.getMongosProcessesNames(sc.Name()), 0)
}

func checkReplicaSetRemoved(t *testing.T, d Deployment, rs ReplicaSetWithProcesses) {
	assert.Nil(t, d.getReplicaSetByName(rs.Rs.Name()))

	for _, p := range rs.Processes {
		checkProcessRemoved(t, d, p.Name())
	}
}

func checkProcessRemoved(t *testing.T, d Deployment, p string) {
	assert.Nil(t, d.getProcessByName(p))
}

func checkNumberOfVotingMembers(t *testing.T, rs ReplicaSetWithProcesses, expectedNumberOfVotingMembers, totalNumberOfMembers int) {
	count := 0
	for _, m := range rs.Rs.Members() {
		if m.Votes() > 0 && m.Priority() > 0 {
			count++
		}
	}
	assert.Equal(t, expectedNumberOfVotingMembers, count)
	assert.Len(t, rs.Rs.Members(), totalNumberOfMembers)
}

func createShards(name string) []ReplicaSetWithProcesses {
	return createSpecificNumberOfShards(3, name)
}

// ********************************   Methods for creating deployment units

func createSpecificNumberOfShards(count int, name string) []ReplicaSetWithProcesses {
	return createSpecificNumberOfShardsAndMongods(count, 3, name)
}

func createShardsSpecificNumberOfMongods(count int, name string) []ReplicaSetWithProcesses {
	return createSpecificNumberOfShardsAndMongods(3, count, name)
}

func createSpecificNumberOfShardsAndMongods(countShards, countMongods int, name string) []ReplicaSetWithProcesses {
	shards := make([]ReplicaSetWithProcesses, countShards)
	for i := range countShards {
		rsName := fmt.Sprintf("%s-%d", name, i)
		options := make([]automationconfig.MemberOptions, countMongods)
		shards[i] = NewReplicaSetWithProcesses(
			NewReplicaSet(rsName, "3.6.3"),
			createReplicaSetProcessesCount(countMongods, rsName),
			options,
			nil,
		)
	}
	return shards
}

func buildRsByProcesses(rsName string, processes []Process) ReplicaSetWithProcesses {
	options := make([]automationconfig.MemberOptions, len(processes))
	return NewReplicaSetWithProcesses(
		NewReplicaSet(rsName, "3.6.3"),
		processes,
		options,
		nil,
	)
}

func createStandalone() Process {
	return NewMongodProcess("merchantsStandalone", "mongo1.some.host", "fake-mongoDBImage", false, &mdbv1.AdditionalMongodConfig{}, defaultMongoDBVersioned("3.6.3"), "", nil, "", architectures.NonStatic)
}

func createMongosProcesses(num int, name, clusterName string) []Process {
	mongosProcesses := make([]Process, num)

	for i := range num {
		idx := strconv.Itoa(i)
		mongosProcesses[i] = NewMongosProcess(name+idx, "mongoS"+idx+".some.host", "fake-mongoDBImage", false, &mdbv1.AdditionalMongodConfig{}, defaultMongoDBVersioned("3.6.3"), "", nil, "", architectures.NonStatic)
		if clusterName != "" {
			mongosProcesses[i].setCluster(clusterName)
		}
	}
	return mongosProcesses
}

func createReplicaSetProcesses(rsName string) []Process {
	return createReplicaSetProcessesCount(3, rsName)
}

func createReplicaSetProcessesCount(count int, rsName string) []Process {
	rsMembers := make([]Process, count)

	for i := range count {
		rsMembers[i] = NewMongodProcess(fmt.Sprintf("%s-%d", rsName, i), fmt.Sprintf("%s-%d.some.host", rsName, i), "fake-mongoDBImage", false, &mdbv1.AdditionalMongodConfig{}, defaultMongoDBVersioned("3.6.3"), "", nil, "", architectures.NonStatic)
		// Note that we don't specify the replicaset config for process
	}
	return rsMembers
}

func createReplicaSetProcessesCountEnt(count int, rsName string) []Process {
	rsMembers := make([]Process, count)

	for i := range count {
		rsMembers[i] = NewMongodProcess(fmt.Sprintf("%s-%d", rsName, i), fmt.Sprintf("%s-%d.some.host", rsName, i), "fake-mongoDBImage", false, &mdbv1.AdditionalMongodConfig{}, defaultMongoDBVersioned("3.6.3-ent"), "", nil, "", architectures.NonStatic)
		// Note that we don't specify the replicaset config for process
	}
	return rsMembers
}

func createConfigSrvRs(name string, check bool) ReplicaSetWithProcesses {
	options := make([]automationconfig.MemberOptions, 3)
	replicaSetWithProcesses := NewReplicaSetWithProcesses(
		NewReplicaSet(name, "3.6.3"),
		createReplicaSetProcesses(name),
		options,
		nil,
	)

	if check {
		for _, p := range replicaSetWithProcesses.Processes {
			p.setClusterRoleConfigSrv()
		}
	}
	return replicaSetWithProcesses
}

func createConfigSrvRsCount(count int, name string, check bool) ReplicaSetWithProcesses {
	options := make([]automationconfig.MemberOptions, count)
	replicaSetWithProcesses := NewReplicaSetWithProcesses(
		NewReplicaSet(name, "3.6.3"),
		createReplicaSetProcessesCount(count, name),
		options,
		nil,
	)

	if check {
		for _, p := range replicaSetWithProcesses.Processes {
			p.setClusterRoleConfigSrv()
		}
	}
	return replicaSetWithProcesses
}

func mergeReplicaSet(d Deployment, rsName string, rsProcesses []Process) ReplicaSetWithProcesses {
	rs := buildRsByProcesses(rsName, rsProcesses)
	d.MergeReplicaSet(rs, nil, nil, nil, zap.S())
	return rs
}

func mergeStandalone(d Deployment, s Process) Process {
	d.MergeStandalone(s, nil, nil, zap.S())
	return s
}

func defaultMongoDBVersioned(version string) mdbv1.DbSpec {
	spec := mdbv1.NewReplicaSetBuilder().SetVersion(version).Build().Spec
	return &spec
}

func TestGetNumberOfExcessProcesses_ExternalMembersNotCountedAsExcess(t *testing.T) {
	d := NewDeployment()
	rs0 := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(3, "my-rs"))
	d.MergeReplicaSet(rs0, nil, nil, nil, zap.S())

	extProcess := NewMongodProcess(
		"ext-0", "ext-0.external.host",
		"fake-image", false,
		&mdbv1.AdditionalMongodConfig{},
		defaultMongoDBVersioned("6.0.0"),
		"", nil, "", architectures.NonStatic,
	)
	d["processes"] = append(d.GetProcesses(), extProcess)

	// Without declaring ext-0 as external: it is excess
	assert.Equal(t, 1, d.GetNumberOfExcessProcesses("my-rs", nil))

	// Declaring ext-0 as external by process name: no longer excess
	assert.Equal(t, 0, d.GetNumberOfExcessProcesses("my-rs", []string{"ext-0"}))
}

func TestCheckProcessFields_ProcessNotFound(t *testing.T) {
	d := NewDeployment()
	assert.False(t, d.CheckProcessFields("nonexistent", "host:27017", "mongod", "my-rs"))
}

func TestCheckProcessFields_HostnameMismatch(t *testing.T) {
	d := NewDeployment()
	mergeReplicaSet(d, "my-rs", createReplicaSetProcessesCount(1, "my-rs"))
	assert.False(t, d.CheckProcessFields("my-rs-0", "wrong-host:27017", "mongod", "my-rs"))
}

func TestCheckProcessFields_TypeMismatch(t *testing.T) {
	d := NewDeployment()
	mergeReplicaSet(d, "my-rs", createReplicaSetProcessesCount(1, "my-rs"))
	assert.False(t, d.CheckProcessFields("my-rs-0", "my-rs-0.some.host:27017", "mongos", "my-rs"))
}

func TestCheckProcessFields_MongodInCorrectRS(t *testing.T) {
	d := NewDeployment()
	mergeReplicaSet(d, "my-rs", createReplicaSetProcessesCount(1, "my-rs"))
	assert.True(t, d.CheckProcessFields("my-rs-0", "my-rs-0.some.host:27017", "mongod", "my-rs"))
}

func TestCheckProcessFields_MongodInWrongRS(t *testing.T) {
	d := NewDeployment()
	mergeReplicaSet(d, "my-rs", createReplicaSetProcessesCount(1, "my-rs"))
	assert.False(t, d.CheckProcessFields("my-rs-0", "my-rs-0.some.host:27017", "mongod", "other-rs"))
}

func TestCheckProcessFields_MongosNoRSCheck(t *testing.T) {
	d := NewDeployment()
	mongosProcesses := createMongosProcesses(1, "mongos", "")
	d["processes"] = append(d.GetProcesses(), mongosProcesses[0])

	p := mongosProcesses[0]
	expectedHostname := fmt.Sprintf("%s:%s", p.HostName(), p.Port())
	assert.True(t, d.CheckProcessFields(p.Name(), expectedHostname, "mongos", ""))
}

func TestMergeReplicaSet_ExternalMembersPreservedInDeployment(t *testing.T) {
	d := NewDeployment()

	omRs := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(3, "my-rs"))
	d.MergeReplicaSet(omRs, nil, nil, nil, zap.S())

	// Simulate OM having an external member in the RS members list
	extMember := ReplicaSetMember{}
	extMember["host"] = "ext-0.external.host:27017"
	extMember["_id"] = 3
	extMember["votes"] = 1
	extMember["priority"] = float32(1)
	extMember["tags"] = map[string]string{}
	rs := d.GetReplicaSets()[0]
	rs.setMembers(append(rs.Members(), extMember))

	// Second merge: operator still only knows 3 members; ext member declared by host
	operatorRs := buildRsByProcesses("my-rs", createReplicaSetProcessesCount(3, "my-rs"))
	externalMembers := []string{"ext-0.external.host:27017"}
	d.MergeReplicaSet(operatorRs, nil, nil, externalMembers, zap.S())

	memberHosts := make([]string, 0)
	for _, m := range d.GetReplicaSets()[0].Members() {
		memberHosts = append(memberHosts, m.Name())
	}
	assert.Contains(t, memberHosts, "ext-0.external.host:27017")
	assert.Len(t, d.GetReplicaSets()[0].Members(), 4)
}

func TestLimitVotingMembers_SkipsWhenExternalMembersPresent(t *testing.T) {
	d := NewDeployment()
	rs := ReplicaSet{"_id": "my-rs"}
	members := []ReplicaSetMember{
		{"_id": 0, "host": "rs-0", "votes": 1, "priority": float32(1)},
		{"_id": 1, "host": "rs-1", "votes": 1, "priority": float32(1)},
		{"_id": 2, "host": "rs-2", "votes": 1, "priority": float32(1)},
		{"_id": 3, "host": "rs-3", "votes": 1, "priority": float32(1)},
		{"_id": 4, "host": "rs-4", "votes": 1, "priority": float32(1)},
		{"_id": 5, "host": "rs-5", "votes": 1, "priority": float32(1)},
		{"_id": 6, "host": "rs-6", "votes": 1, "priority": float32(1)},
		// 8th member would normally be zeroed by limitVotingMembers
		{"_id": 7, "host": "ext-0", "votes": 1, "priority": float32(1)},
	}
	rs["members"] = members
	d["replicaSets"] = []ReplicaSet{rs}

	d.limitVotingMembers("my-rs", []string{"ext-0"})

	got := d.getReplicaSetByName("my-rs").Members()
	require.Len(t, got, 8)
	for i, m := range got {
		assert.Equal(t, 1, m.Votes(), "member %d (%s) votes should be unchanged", i, m.Name())
		assert.Equal(t, float32(1), m.Priority(), "member %d (%s) priority should be unchanged", i, m.Name())
	}
}

func TestLimitVotingMembers_AppliesNormallyWhenNoExternalMembers(t *testing.T) {
	d := NewDeployment()
	rs := ReplicaSet{"_id": "my-rs"}
	members := []ReplicaSetMember{
		{"_id": 0, "host": "rs-0", "votes": 1, "priority": float32(1)},
		{"_id": 1, "host": "rs-1", "votes": 1, "priority": float32(1)},
		{"_id": 2, "host": "rs-2", "votes": 1, "priority": float32(1)},
		{"_id": 3, "host": "rs-3", "votes": 1, "priority": float32(1)},
		{"_id": 4, "host": "rs-4", "votes": 1, "priority": float32(1)},
		{"_id": 5, "host": "rs-5", "votes": 1, "priority": float32(1)},
		{"_id": 6, "host": "rs-6", "votes": 1, "priority": float32(1)},
		{"_id": 7, "host": "rs-7", "votes": 1, "priority": float32(1)},
	}
	rs["members"] = members
	d["replicaSets"] = []ReplicaSet{rs}

	d.limitVotingMembers("my-rs", nil)

	got := d.getReplicaSetByName("my-rs").Members()
	require.Len(t, got, 8)
	// First 7 still voting, 8th zeroed by the legacy auto-adjust
	for i := range 7 {
		assert.Equal(t, 1, got[i].Votes(), "member %d should still be voting", i)
	}
	assert.Equal(t, 0, got[7].Votes(), "8th member should be zeroed")
	assert.Equal(t, float32(0), got[7].Priority(), "8th member priority should be zeroed")
}

func TestSetDownloadBase(t *testing.T) {
	t.Run("custom download base is set", func(t *testing.T) {
		d := NewDeployment()

		d.SetDownloadBase("/custom/download/base")

		assert.Equal(t, "/custom/download/base", d.DownloadBase())
	})

	t.Run("default download base is not set", func(t *testing.T) {
		d := NewDeployment()

		d.SetDownloadBase(util.DefaultPvcMmsMountPath)

		assert.Empty(t, d.DownloadBase())
		assert.NotContains(t, d, "options")
	})
}

func TestSetDesiredInfraRevision(t *testing.T) {
	rsName := "fooRs"
	allProcessNames := []string{rsName + "-0", rsName + "-1", rsName + "-2"}

	tests := []struct {
		name              string
		processNames      []string
		revision          string
		existingRevisions map[string]string
		expectedRevisions map[string]string
	}{
		{
			name:         "sets revision on all named processes",
			processNames: allProcessNames,
			revision:     "rev-1",
			expectedRevisions: map[string]string{
				rsName + "-0": "rev-1",
				rsName + "-1": "rev-1",
				rsName + "-2": "rev-1",
			},
		},
		{
			name:         "leaves processes outside the named list untouched",
			processNames: []string{rsName + "-1"},
			revision:     "rev-1",
			expectedRevisions: map[string]string{
				rsName + "-1": "rev-1",
			},
		},
		{
			name:              "skips unknown process names",
			processNames:      []string{"unknown-0"},
			revision:          "rev-1",
			expectedRevisions: map[string]string{},
		},
		{
			name:              "empty revision is a no-op",
			processNames:      allProcessNames,
			revision:          "",
			existingRevisions: map[string]string{rsName + "-0": "rev-old"},
			expectedRevisions: map[string]string{rsName + "-0": "rev-old"},
		},
		{
			name:              "overwrites an existing revision",
			processNames:      []string{rsName + "-0"},
			revision:          "rev-new",
			existingRevisions: map[string]string{rsName + "-0": "rev-old"},
			expectedRevisions: map[string]string{rsName + "-0": "rev-new"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDeployment()
			mergeReplicaSet(d, rsName, createReplicaSetProcesses(rsName))
			for name, revision := range tt.existingRevisions {
				d.ProcessMap()[name][DesiredInfraRevisionField] = revision
			}

			d.SetDesiredInfraRevision(tt.processNames, tt.revision)

			processes := d.GetProcesses()
			require.Len(t, processes, len(allProcessNames))
			for _, p := range processes {
				expectedRevision, ok := tt.expectedRevisions[p.Name()]
				if !ok {
					assert.NotContains(t, p, DesiredInfraRevisionField, p.Name())
					continue
				}
				assert.Equal(t, expectedRevision, p[DesiredInfraRevisionField], p.Name())
			}
		})
	}
}
