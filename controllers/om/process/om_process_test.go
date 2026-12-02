package process

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	mdbmultiv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/maputil"
)

const (
	defaultMongoDBImage = "mongodb/mongodb-enterprise-server:7.0.0"
	defaultFCV          = "7.0"
	defaultNamespace    = "test-namespace"
)

func TestCreateMongodProcessesFromMongoDB(t *testing.T) {
	t.Run("Happy path - creates processes with correct integration", func(t *testing.T) {
		mdb := baseReplicaSet("test-rs", 3)
		processes := CreateMongodProcessesFromMongoDB(
			defaultMongoDBImage,
			false,
			mdb,
			3,
			defaultFCV,
			"",
			architectures.NonStatic,
			false,
		)

		assert.Len(t, processes, 3, "Should create 3 processes")

		// Verify basic integration - processes are created with correct names and FCV
		for i, process := range processes {
			expectedName := fmt.Sprintf("k8s/%s/test-rs-%d", defaultNamespace, i)
			assert.Equal(t, expectedName, process.Name(), "Process name should be generated correctly")
			assert.Equal(t, defaultFCV, process.FeatureCompatibilityVersion(), "FCV should be set correctly")
			assert.NotEmpty(t, process.HostName(), "Hostname should be generated")
		}
	})

	t.Run("Limit parameter controls process count", func(t *testing.T) {
		mdb := baseReplicaSet("scale-rs", 5)

		// Test limit less than members (scale up in progress)
		processesScaleUp := CreateMongodProcessesFromMongoDB(
			defaultMongoDBImage,
			false,
			mdb,
			3, // limit
			defaultFCV,
			"",
			architectures.NonStatic,
			false,
		)
		assert.Len(t, processesScaleUp, 3, "Limit should control process count during scale up")

		// Test limit greater than members (scale down in progress)
		processesScaleDown := CreateMongodProcessesFromMongoDB(
			defaultMongoDBImage,
			false,
			mdb,
			7, // limit
			defaultFCV,
			"",
			architectures.NonStatic,
			false,
		)
		assert.Len(t, processesScaleDown, 7, "Limit should control process count during scale down")

		// Test limit zero
		processesZero := CreateMongodProcessesFromMongoDB(
			defaultMongoDBImage,
			false,
			mdb,
			0, // limit
			defaultFCV,
			"",
			architectures.NonStatic,
			false,
		)
		assert.Empty(t, processesZero, "Zero limit should create empty process slice")
	})

	t.Run("TLS cert path flows through to processes", func(t *testing.T) {
		mdb := baseReplicaSet("tls-rs", 2)
		mdb.Spec.Security = &mdbv1.Security{
			TLSConfig: &mdbv1.TLSConfig{Enabled: true},
		}

		tlsCertPath := "/custom/path/to/cert.pem"
		processes := CreateMongodProcessesFromMongoDB(
			defaultMongoDBImage,
			false,
			mdb,
			2,
			defaultFCV,
			tlsCertPath,
			architectures.NonStatic,
			false,
		)

		assert.Len(t, processes, 2)

		// Verify TLS configuration is properly integrated
		for i, process := range processes {
			tlsConfig := process.TLSConfig()
			assert.NotNil(t, tlsConfig, "TLS config should be set when cert path provided")
			assert.Equal(t, tlsCertPath, tlsConfig["certificateKeyFile"], "TLS cert path should match at index %d", i)
		}
	})
}

func TestCreateMongodProcessesFromMongoDB_AdditionalConfig(t *testing.T) {
	config := mdbv1.NewAdditionalMongodConfig("storage.engine", "inMemory").
		AddOption("replication.oplogSizeMB", 2048)

	mdb := mdbv1.NewReplicaSetBuilder().
		SetName("config-rs").
		SetNamespace(defaultNamespace).
		SetMembers(2).
		SetVersion("7.0.0").
		SetFCVersion(defaultFCV).
		SetAdditionalConfig(config).
		Build()

	processes := CreateMongodProcessesFromMongoDB(
		defaultMongoDBImage,
		false,
		mdb,
		2,
		defaultFCV,
		"",
		architectures.NonStatic,
		false,
	)

	assert.Len(t, processes, 2)

	for i, process := range processes {
		assert.Equal(t, "inMemory", maputil.ReadMapValueAsInterface(process.Args(), "storage", "engine"),
			"Storage engine mismatch at index %d", i)
		assert.Equal(t, 2048, maputil.ReadMapValueAsInterface(process.Args(), "replication", "oplogSizeMB"),
			"OplogSizeMB mismatch at index %d", i)
	}
}

func baseReplicaSet(name string, members int) *mdbv1.MongoDB {
	return mdbv1.NewReplicaSetBuilder().
		SetName(name).
		SetNamespace(defaultNamespace).
		SetMembers(members).
		SetVersion("7.0.0").
		SetFCVersion(defaultFCV).
		Build()
}

func TestCreateMongodProcessesWithLimitMulti_NewNaming(t *testing.T) {
	built := mdbmultiv1.DefaultMultiReplicaSetBuilder().Build()
	built.Spec.ClusterSpecList = mdbv1.ClusterSpecList{
		{ClusterName: "cluster-0", Members: 2},
		{ClusterName: "cluster-1", Members: 1},
	}

	processes, err := CreateMongodProcessesWithLimitMulti(
		defaultMongoDBImage, false, *built, built.Spec.ClusterSpecList, "", "", architectures.NonStatic, false,
	)

	assert.NoError(t, err)
	assert.Len(t, processes, 3)
	for _, p := range processes {
		assert.True(t, strings.HasPrefix(p.Name(), "k8s/"),
			"expected k8s/ prefix, got: %s", p.Name())
	}
}

func TestCreateMongodProcessesWithLimitMulti_LegacyNaming(t *testing.T) {
	built := mdbmultiv1.DefaultMultiReplicaSetBuilder().Build()
	built.Spec.ClusterSpecList = mdbv1.ClusterSpecList{
		{ClusterName: "cluster-0", Members: 2},
	}

	processes, err := CreateMongodProcessesWithLimitMulti(
		defaultMongoDBImage, false, *built, built.Spec.ClusterSpecList, "", "", architectures.NonStatic, true,
	)

	assert.NoError(t, err)
	assert.Len(t, processes, 2)
	for _, p := range processes {
		assert.False(t, strings.HasPrefix(p.Name(), "k8s/"),
			"expected no k8s/ prefix in legacy mode, got: %s", p.Name())
	}
}

func TestCreateMongodProcessesWithLimitMulti_HostnamesGenerated(t *testing.T) {
	built := mdbmultiv1.DefaultMultiReplicaSetBuilder().Build()
	built.Spec.ClusterSpecList = mdbv1.ClusterSpecList{
		{ClusterName: "cluster-0", Members: 1},
	}

	processes, err := CreateMongodProcessesWithLimitMulti(
		defaultMongoDBImage, false, *built, built.Spec.ClusterSpecList, "", "", architectures.NonStatic, false,
	)

	assert.NoError(t, err)
	assert.Len(t, processes, 1)
	assert.NotEmpty(t, processes[0].HostName())
}

func TestIsResourceProcess(t *testing.T) {
	tests := []struct {
		name          string
		resourceName  string
		namespace     string
		processName   string
		expectedMatch bool
	}{
		{name: "legacy pod 0", resourceName: "rs", namespace: "ns", processName: "rs-0", expectedMatch: true},
		{name: "legacy pod 12", resourceName: "rs", namespace: "ns", processName: "rs-12", expectedMatch: true},
		{name: "prefixed pod", resourceName: "rs", namespace: "ns", processName: "k8s/ns/rs-0", expectedMatch: true},
		{name: "process named like the resource", resourceName: "rs", namespace: "ns", processName: "rs", expectedMatch: true},
		{name: "prefixed process named like the resource", resourceName: "rs", namespace: "ns", processName: "k8s/ns/rs", expectedMatch: true},
		{name: "no pod index after dash", resourceName: "rs", namespace: "ns", processName: "rs-"},
		{name: "prefixed no pod index after dash", resourceName: "rs", namespace: "ns", processName: "k8s/ns/rs-"},
		{name: "other resource", resourceName: "rs", namespace: "ns", processName: "other-0"},
		{name: "resource name prefix", resourceName: "rs", namespace: "ns", processName: "rsx-0"},
		{name: "resource name suffix", resourceName: "rs", namespace: "ns", processName: "xrs-0"},
		{name: "other namespace", resourceName: "rs", namespace: "ns", processName: "k8s/other/rs-0"},
		{name: "empty process name", resourceName: "rs", namespace: "ns", processName: ""},
		{name: "multi-cluster pod", resourceName: "mrs", namespace: "ns", processName: "mrs-1-0", expectedMatch: true},
		{name: "prefixed multi-cluster pod", resourceName: "mrs", namespace: "ns", processName: "k8s/ns/mrs-1-2", expectedMatch: true},
		{name: "mongos pod", resourceName: "sc", namespace: "ns", processName: "sc-mongos-0", expectedMatch: true},
		{name: "prefixed config srv pod", resourceName: "sc", namespace: "ns", processName: "k8s/ns/sc-config-1", expectedMatch: true},
		{name: "multi-cluster shard pod", resourceName: "sc", namespace: "ns", processName: "sc-0-1", expectedMatch: true},
		{name: "prefixed multi-cluster shard pod", resourceName: "sc", namespace: "ns", processName: "k8s/ns/sc-0-1-0", expectedMatch: true},
		{name: "regex metacharacters in the resource name", resourceName: "my.rs", namespace: "ns", processName: "myXrs-0"},
		{name: "metacharacter resource name matches literally", resourceName: "my.rs", namespace: "ns", processName: "my.rs-0", expectedMatch: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expectedMatch, IsResourceProcess(tt.processName, tt.resourceName, tt.namespace))
		})
	}
}
