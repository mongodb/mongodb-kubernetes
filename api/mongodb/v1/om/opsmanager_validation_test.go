package om

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/versionutil"
)

func TestOpsManager_ValidateUpdate_MetadataOnlyChanges(t *testing.T) {
	// A stored invalid spec must not block finalizer metadata updates. Changed specs remain
	// validated.
	invalidVersion := func(version string) func() *MongoDBOpsManager {
		return func() *MongoDBOpsManager {
			om := NewOpsManagerBuilderDefault().Build()
			om.Spec.Version = version
			return om
		}
	}

	tests := []struct {
		name    string
		old     func() *MongoDBOpsManager
		new     func() *MongoDBOpsManager
		wantErr bool
	}{
		{
			name: "adding the removal finalizer to an invalid stored spec is accepted",
			old:  invalidVersion("not-a-version"),
			new: func() *MongoDBOpsManager {
				om := invalidVersion("not-a-version")()
				om.Finalizers = []string{util.OpsManagerFinalizer}
				return om
			},
		},
		{
			name: "removing the removal finalizer from an invalid stored spec is accepted",
			old: func() *MongoDBOpsManager {
				om := invalidVersion("not-a-version")()
				om.Finalizers = []string{util.OpsManagerFinalizer}
				return om
			},
			new: invalidVersion("not-a-version"),
		},
		{
			name:    "a changed invalid spec is still rejected",
			old:     invalidVersion("not-a-version"),
			new:     invalidVersion("still-not-a-version"),
			wantErr: true,
		},
		{
			name: "a changed valid spec is still validated",
			old:  func() *MongoDBOpsManager { return NewOpsManagerBuilderDefault().Build() },
			new: func() *MongoDBOpsManager {
				om := NewOpsManagerBuilderDefault().Build()
				om.Spec.Replicas++
				return om
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (&MongoDBOpsManagerValidator{}).ValidateUpdate(context.Background(), tc.old(), tc.new())
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestOpsManagerValidation(t *testing.T) {
	type args struct {
		testedOm               *MongoDBOpsManager
		expectedPart           status.Part
		expectedErrorMessage   string
		expectedWarningMessage status.Warning
	}
	tests := map[string]args{
		"Valid KMIP configuration": {
			testedOm: NewOpsManagerBuilderDefault().SetBackup(MongoDBOpsManagerBackup{
				Enabled: true,
				Encryption: &Encryption{
					Kmip: &KmipConfig{
						Server: v1.KmipServerConfig{
							CA:  "kmip-ca",
							URL: "kmip.mongodb.com:5696",
						},
					},
				},
			}).Build(),
			expectedPart: status.None,
		},
		"Valid disabled KMIP configuration": {
			testedOm: NewOpsManagerBuilderDefault().SetBackup(MongoDBOpsManagerBackup{
				Enabled: false,
				Encryption: &Encryption{
					Kmip: &KmipConfig{
						Server: v1.KmipServerConfig{
							URL: "::this::is::a::wrong::address",
						},
					},
				},
			}).Build(),
			expectedPart: status.None,
		},
		"Invalid KMIP configuration with wrong url": {
			testedOm: NewOpsManagerBuilderDefault().SetBackup(MongoDBOpsManagerBackup{
				Enabled: true,
				Encryption: &Encryption{
					Kmip: &KmipConfig{
						Server: v1.KmipServerConfig{
							CA:  "kmip-ca",
							URL: "wrong:::url:::123",
						},
					},
				},
			}).Build(),
			expectedErrorMessage: "kmip url can not be splitted into host and port, see address wrong:::url:::123: too many colons in address",
			expectedPart:         status.OpsManager,
		},
		"Invalid KMIP configuration url and no port": {
			testedOm: NewOpsManagerBuilderDefault().SetBackup(MongoDBOpsManagerBackup{
				Enabled: true,
				Encryption: &Encryption{
					Kmip: &KmipConfig{
						Server: v1.KmipServerConfig{
							CA:  "kmip-ca",
							URL: "localhost",
						},
					},
				},
			}).Build(),
			expectedErrorMessage: "kmip url can not be splitted into host and port, see address localhost: missing port in address",
			expectedPart:         status.OpsManager,
		},
		"Invalid KMIP configuration without CA": {
			testedOm: NewOpsManagerBuilderDefault().SetBackup(MongoDBOpsManagerBackup{
				Enabled: true,
				Encryption: &Encryption{
					Kmip: &KmipConfig{
						Server: v1.KmipServerConfig{
							URL: "kmip.mongodb.com:5696",
						},
					},
				},
			}).Build(),
			expectedErrorMessage: "kmip CA ConfigMap name can not be empty",
			expectedPart:         status.OpsManager,
		},
		"Valid default OpsManager": {
			testedOm:     NewOpsManagerBuilderDefault().Build(),
			expectedPart: status.None,
		},
		"Invalid AppDB connectivity spec": {
			testedOm: NewOpsManagerBuilderDefault().
				SetAppDbConnectivity(mdbv1.MongoDBConnectivity{ReplicaSetHorizons: []mdbv1.MongoDBHorizonConfig{}}).
				Build(),
			expectedErrorMessage: "connectivity field is not configurable for application databases",
			expectedPart:         status.AppDb,
		},
		"Invalid AppDB credentials": {
			testedOm: NewOpsManagerBuilderDefault().
				SetAppDbCredentials("invalid").
				Build(),
			expectedErrorMessage: "credentials field is not configurable for application databases",
			expectedPart:         status.AppDb,
		},
		"Invalid AppDB OpsManager config": {
			testedOm: NewOpsManagerBuilderDefault().
				SetOpsManagerConfig(mdbv1.PrivateCloudConfig{}).
				Build(),
			expectedErrorMessage: "opsManager field is not configurable for application databases",
			expectedPart:         status.AppDb,
		},
		"Invalid AppDB CloudManager config": {
			testedOm: NewOpsManagerBuilderDefault().
				SetCloudManagerConfig(mdbv1.PrivateCloudConfig{}).
				Build(),
			expectedErrorMessage: "cloudManager field is not configurable for application databases",
			expectedPart:         status.AppDb,
		},
		"Invalid S3 Store config": {
			testedOm: NewOpsManagerBuilderDefault().
				AddS3SnapshotStore(S3Config{Name: "test", MongoDBUserRef: &MongoDBUserRef{Name: "foo"}}).
				Build(),
			expectedErrorMessage: "'mongodbResourceRef' must be specified if 'mongodbUserRef' is configured (S3 Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Invalid S3 Store config - missing s3SecretRef": {
			testedOm: NewOpsManagerBuilderDefault().
				AddS3SnapshotStore(S3Config{Name: "test", S3SecretRef: nil}).
				Build(),
			expectedErrorMessage: "'s3SecretRef' must be specified if not using IRSA (S3 Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Invalid S3 Store config - missing s3SecretRef.Name": {
			testedOm: NewOpsManagerBuilderDefault().
				AddS3SnapshotStore(S3Config{Name: "test", S3SecretRef: &SecretRef{}}).
				Build(),
			expectedErrorMessage: "'s3SecretRef' must be specified if not using IRSA (S3 Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Invalid S3 Store config - objectLock enabled for version older than 8.0.19": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.18").
				AddS3SnapshotStore(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, ObjectLockEnabled: new(true)}).
				Build(),
			expectedErrorMessage: "'objectLockEnabled' can be configured only for Ops Manager versions >= 8.0.19 (S3 Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Valid S3 Store config - objectLockEnabled set for version newer than 8.0.19": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.19").
				AddS3SnapshotStore(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, ObjectLockEnabled: new(true)}).
				Build(),
			expectedPart: status.None,
		},
		"Valid S3 Store config - no s3SecretRef if irsaEnabled": {
			testedOm: NewOpsManagerBuilderDefault().
				AddS3SnapshotStore(S3Config{Name: "test", IRSAEnabled: true}).
				Build(),
			expectedPart: status.None,
		},
		"Valid S3 Store config with warning - s3SecretRef present when irsaEnabled": {
			testedOm: NewOpsManagerBuilderDefault().
				AddS3SnapshotStore(S3Config{Name: "test", S3SecretRef: &SecretRef{}, IRSAEnabled: true}).
				Build(),
			expectedWarningMessage: "'s3SecretRef' must not be specified if using IRSA (S3 Store: test)",
			expectedPart:           status.OpsManager,
		},
		"Invalid S3 OpLog Store config - missing s3SecretRef": {
			testedOm: NewOpsManagerBuilderDefault().
				AddS3OplogStoreConfig(S3Config{Name: "test", S3SecretRef: nil}).
				Build(),
			expectedErrorMessage: "'s3SecretRef' must be specified if not using IRSA (S3 OpLog Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Invalid S3 OpLog Store config - missing s3SecretRef.Name": {
			testedOm: NewOpsManagerBuilderDefault().
				AddS3OplogStoreConfig(S3Config{Name: "test", S3SecretRef: &SecretRef{}}).
				Build(),
			expectedErrorMessage: "'s3SecretRef' must be specified if not using IRSA (S3 OpLog Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Valid S3 OpLog Store config - objectLock enabled": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.28").
				AddS3OplogStoreConfig(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, ObjectLockEnabled: new(true)}).
				Build(),
			expectedPart: status.None,
		},
		"Invalid S3 OpLog Store config - objectLock enabled for version older than 8.0.28": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.27").
				AddS3OplogStoreConfig(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, ObjectLockEnabled: new(true)}).
				Build(),
			expectedErrorMessage: "'objectLockEnabled' can be configured only for Ops Manager versions >= 8.0.28 (S3 OpLog Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Invalid S3 OpLog Store config - objectLockEnabled explicitly disabled for version older than 8.0.28": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.27").
				AddS3OplogStoreConfig(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, ObjectLockEnabled: new(false)}).
				Build(),
			expectedErrorMessage: "'objectLockEnabled' can be configured only for Ops Manager versions >= 8.0.28 (S3 OpLog Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Invalid S3 Store config - object lock retention fields for version older than 8.0.27": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.26").
				AddS3SnapshotStore(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, ObjectRetentionDays: new(30)}).
				Build(),
			expectedErrorMessage: "'objectRetentionDays' and 'objectRetentionMode' can be configured only for Ops Manager versions >= 8.0.27 (S3 Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Valid S3 Store config - object lock retention fields at exactly the 8.0.27 version floor": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.27").
				AddS3SnapshotStore(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, ObjectLockEnabled: new(true), ObjectRetentionDays: new(30), ObjectRetentionMode: new("GOVERNANCE")}).
				Build(),
			expectedPart: status.None,
		},
		"Invalid S3 OpLog Store config - object lock retention fields for version older than 8.0.28": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.27").
				AddS3OplogStoreConfig(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, ObjectRetentionDays: new(30)}).
				Build(),
			expectedErrorMessage: "'objectRetentionDays' and 'objectRetentionMode' can be configured only for Ops Manager versions >= 8.0.28 (S3 OpLog Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Valid S3 OpLog Store config - object lock retention fields at exactly the 8.0.28 version floor": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.28").
				AddS3OplogStoreConfig(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, ObjectLockEnabled: new(true), ObjectRetentionDays: new(30), ObjectRetentionMode: new("GOVERNANCE")}).
				Build(),
			expectedPart: status.None,
		},
		"Invalid S3 Store config - portableBackupEnabled for version older than 8.0.28": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.27").
				AddS3SnapshotStore(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, PortableBackupEnabled: new(true)}).
				Build(),
			expectedErrorMessage: "'portableBackupEnabled' can be configured only for Ops Manager versions >= 8.0.28 (8.0.x) or >= 9.0.2 (S3 Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Invalid S3 OpLog Store config - portableBackupEnabled for 9.0.1": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("9.0.1").
				AddS3OplogStoreConfig(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, PortableBackupEnabled: new(false)}).
				Build(),
			expectedErrorMessage: "'portableBackupEnabled' can be configured only for Ops Manager versions >= 8.0.28 (8.0.x) or >= 9.0.2 (S3 OpLog Store: test)",
			expectedPart:         status.OpsManager,
		},
		"Valid S3 Store config - portableBackupEnabled at exactly the 8.0.28 version floor": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("8.0.28").
				AddS3SnapshotStore(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, PortableBackupEnabled: new(true)}).
				Build(),
			expectedPart: status.None,
		},
		"Valid S3 OpLog Store config - portableBackupEnabled at exactly the 9.0.2 version floor": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("9.0.2").
				AddS3OplogStoreConfig(S3Config{Name: "test", S3SecretRef: &SecretRef{Name: "test"}, PortableBackupEnabled: new(true)}).
				Build(),
			expectedPart: status.None,
		},
		"Valid S3 OpLog Store config - no s3SecretRef if irsaEnabled": {
			testedOm: NewOpsManagerBuilderDefault().
				AddS3OplogStoreConfig(S3Config{Name: "test", IRSAEnabled: true}).
				Build(),
			expectedPart: status.None,
		},
		"Valid S3 OpLog Store config with warning - s3SecretRef present when irsaEnabled": {
			testedOm: NewOpsManagerBuilderDefault().
				AddS3OplogStoreConfig(S3Config{Name: "test", S3SecretRef: &SecretRef{}, IRSAEnabled: true}).
				Build(),
			expectedWarningMessage: "'s3SecretRef' must not be specified if using IRSA (S3 OpLog Store: test)",
			expectedPart:           status.OpsManager,
		},
		"Invalid OpsManager version": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("4.4").
				Build(),
			expectedErrorMessage: "'4.4' is an invalid value for spec.version: Ops Manager Status spec.version 4.4 is invalid",
			expectedPart:         status.OpsManager,
		},
		"Invalid foo OpsManager version": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("foo").
				Build(),
			expectedErrorMessage: "'foo' is an invalid value for spec.version: Ops Manager Status spec.version foo is invalid",
			expectedPart:         status.OpsManager,
		},
		"Invalid 4_4.4.0 OpsManager version": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("4_4.4.0").
				Build(),
			expectedErrorMessage: "'4_4.4.0' is an invalid value for spec.version: Ops Manager Status spec.version 4_4.4.0 is invalid",
			expectedPart:         status.OpsManager,
		},
		"Invalid 4.4_4.0 OpsManager version": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("4.4_4.0").
				Build(),
			expectedErrorMessage: "'4.4_4.0' is an invalid value for spec.version: Ops Manager Status spec.version 4.4_4.0 is invalid",
			expectedPart:         status.OpsManager,
		},
		"Invalid 4.4.0_0 OpsManager version": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("4.4.0_0").
				Build(),
			expectedErrorMessage: "'4.4.0_0' is an invalid value for spec.version: Ops Manager Status spec.version 4.4.0_0 is invalid",
			expectedPart:         status.OpsManager,
		},
		"Invalid 4.4.4.4 OpsManager version": {
			testedOm: NewOpsManagerBuilderDefault().
				SetVersion("4.4.4.4").
				Build(),
			expectedErrorMessage: "'4.4.4.4' is an invalid value for spec.version: Ops Manager Status spec.version 4.4.4.4 is invalid",
			expectedPart:         status.OpsManager,
		},
		"Valid 4.0.0 OpsManager version": {
			testedOm:     NewOpsManagerBuilderDefault().SetVersion("4.0.0").Build(),
			expectedPart: status.None,
		},
		"Valid 4.2.0-rc1 OpsManager version": {
			testedOm:     NewOpsManagerBuilderDefault().SetVersion("4.2.0-rc1").Build(),
			expectedPart: status.None,
		},
		"Valid 4.5.0-ent OpsManager version": {
			testedOm:     NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").Build(),
			expectedPart: status.None,
		},
		"Topology error precedes AppDB clusterSpecList error when both apply": {
			testedOm: NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").
				SetOpsManagerTopology(mdbv1.ClusterTopologySingleCluster).
				SetOpsManagerClusterSpecList([]ClusterSpecOMItem{{ClusterName: "test"}}).
				SetAppDBClusterSpecList([]mdbv1.ClusterSpecItem{{ClusterName: "test"}}).
				Build(),
			expectedPart:         status.OpsManager,
			expectedErrorMessage: "Topology 'MultiCluster' must be specified while setting a not empty spec.clusterSpecList",
		},
		"Single cluster AppDB deployment should have empty clusterSpecList": {
			testedOm: NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").
				SetOpsManagerTopology(mdbv1.ClusterTopologySingleCluster).
				SetAppDBClusterSpecList([]mdbv1.ClusterSpecItem{{ClusterName: "test"}}).
				Build(),
			expectedPart:         status.OpsManager,
			expectedErrorMessage: "Single cluster AppDB deployment should have empty clusterSpecList",
		},
		"Multi cluster AppDB deployment should have non-empty clusterSpecList": {
			testedOm: NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").
				SetAppDBTopology(ClusterTopologyMultiCluster).
				Build(),
			expectedPart:         status.AppDb,
			expectedErrorMessage: "ClusterSpecList empty is not allowed, please define at least one cluster",
		},
		"Multi cluster OM should have non-empty clusterSpecList": {
			testedOm: NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").
				SetOpsManagerTopology(mdbv1.ClusterTopologyMultiCluster).
				Build(),
			expectedPart:         status.OpsManager,
			expectedErrorMessage: "At least one ClusterSpecList entry must be specified for MultiCluster mode OM",
		},
		"Multi cluster OM with backup enabled should have backup members configured": {
			testedOm: NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").
				SetOpsManagerTopology(mdbv1.ClusterTopologyMultiCluster).
				SetOpsManagerClusterSpecList([]ClusterSpecOMItem{{ClusterName: "test", Members: 1}}).
				SetBackup(MongoDBOpsManagerBackup{Enabled: true}).
				Build(),
			expectedPart:         status.OpsManager,
			expectedErrorMessage: "At least one ClusterSpecList item must have backup members configured",
		},
		"Multi cluster OM with backup members configured is valid": {
			testedOm: NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").
				SetOpsManagerTopology(mdbv1.ClusterTopologyMultiCluster).
				SetOpsManagerClusterSpecList([]ClusterSpecOMItem{{ClusterName: "test", Members: 1, Backup: &MongoDBOpsManagerBackupClusterSpecItem{Members: 1}}}).
				SetBackup(MongoDBOpsManagerBackup{Enabled: true}).
				Build(),
			expectedPart: status.None,
		},
		"Topology 'MultiCluster' must be specified while setting a not empty spec.clusterSpecList": {
			testedOm: NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").
				SetOpsManagerTopology(mdbv1.ClusterTopologySingleCluster).
				SetOpsManagerClusterSpecList([]ClusterSpecOMItem{{ClusterName: "test"}}).
				Build(),
			expectedPart:         status.OpsManager,
			expectedErrorMessage: "Topology 'MultiCluster' must be specified while setting a not empty spec.clusterSpecList",
		},
		"Uniform externalDomain can be overwritten multi cluster AppDB": {
			testedOm: NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").
				SetAppDBTopology(ClusterTopologyMultiCluster).
				SetAppDbExternalAccess(mdbv1.ExternalAccessConfiguration{
					ExternalDomain: new("test"),
				}).
				SetAppDBClusterSpecList([]mdbv1.ClusterSpecItem{
					{
						ClusterName: "cluster1",
						Members:     1,
						ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
							ExternalDomain: new("test1"),
						},
					},
					{
						ClusterName: "cluster2",
						Members:     1,
						ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
							ExternalDomain: new("test2"),
						},
					},
					{
						ClusterName: "cluster3",
						Members:     1,
						ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
							ExternalDomain: new("test3"),
						},
					},
				}).
				Build(),
			expectedPart:         status.None,
			expectedErrorMessage: "",
		},
		"Uniform externalDomain is not allowed for multi cluster AppDB": {
			testedOm: NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").
				SetAppDBTopology(ClusterTopologyMultiCluster).
				SetAppDbExternalAccess(mdbv1.ExternalAccessConfiguration{
					ExternalDomain: new("test"),
				}).
				SetAppDBClusterSpecList([]mdbv1.ClusterSpecItem{
					{
						ClusterName: "cluster1",
						Members:     1,
					},
					{
						ClusterName: "cluster2",
						Members:     1,
					},
					{
						ClusterName: "cluster3",
						Members:     1,
					},
				}).
				Build(),
			expectedPart: status.AppDb,
			expectedErrorMessage: "Multiple member clusters with the same externalDomain (test) are not allowed. " +
				"Check if all spec.applicationDatabase.clusterSpecList[*].externalAccess.externalDomain fields are defined and are unique.",
		},
		"Multiple member clusters with the same externalDomain are not allowed": {
			testedOm: NewOpsManagerBuilderDefault().SetVersion("4.5.0-ent").
				SetAppDBTopology(ClusterTopologyMultiCluster).
				SetAppDBClusterSpecList([]mdbv1.ClusterSpecItem{
					{
						ClusterName: "cluster1",
						Members:     1,
						ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
							ExternalDomain: new("test"),
						},
					},
					{
						ClusterName: "cluster2",
						Members:     1,
						ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
							ExternalDomain: new("test"),
						},
					},
					{
						ClusterName: "cluster3",
						Members:     1,
						ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
							ExternalDomain: new("test"),
						},
					},
				}).
				Build(),
			expectedPart: status.AppDb,
			expectedErrorMessage: "Multiple member clusters with the same externalDomain (test) are not allowed. " +
				"Check if all spec.applicationDatabase.clusterSpecList[*].externalAccess.externalDomain fields are defined and are unique.",
		},
	}

	for testName := range tests {
		t.Run(testName, func(t *testing.T) {
			testConfig := tests[testName]
			part, err := testConfig.testedOm.ProcessValidationsOnReconcile()

			if testConfig.expectedErrorMessage != "" {
				require.NotNil(t, err)
				assert.Equal(t, testConfig.expectedPart, part)
				assert.Equal(t, testConfig.expectedErrorMessage, err.Error())
			} else {
				require.NoError(t, err)
				assert.Equal(t, status.None, part)
			}

			if testConfig.expectedWarningMessage != "" {
				warnings := testConfig.testedOm.GetStatusWarnings(testConfig.expectedPart)
				assert.Contains(t, warnings, testConfig.expectedWarningMessage)
			}
		})
	}
}

func TestOpsManagerValidation_AppDBAndExternalRef(t *testing.T) {
	type args struct {
		testedOm             *MongoDBOpsManager
		expectedPart         status.Part
		expectedErrorMessage string
	}

	tests := map[string]args{
		"applicationDatabase only": {
			testedOm: NewOpsManagerBuilderDefault().
				SetName("om-test").
				Build(),
		},
		"externalApplicationDatabaseRef only": {
			testedOm: NewOpsManagerBuilderDefault().
				SetName("om-test").
				SetAppDBToNil().
				SetExternalAppDBRef(ExternalAppDBRef{Name: "om-test-db", Kind: "MongoDB"}).
				Build(),
		},
		"applicationDatabase and externalApplicationDatabaseRef both set": {
			testedOm: NewOpsManagerBuilderDefault().
				SetName("om-test").
				SetExternalAppDBRef(ExternalAppDBRef{Name: "om-test-db", Kind: "MongoDB"}).
				Build(),
		},
		"externalApplicationDatabaseRef mismatching name": {
			testedOm: NewOpsManagerBuilderDefault().
				SetName("om-test").
				SetAppDBToNil().
				SetExternalAppDBRef(ExternalAppDBRef{Name: "om-test-other", Kind: "MongoDB"}).
				Build(),
			expectedPart:         status.OpsManager,
			expectedErrorMessage: "spec.externalApplicationDatabaseRef.name must be om-test-db",
		},
		"externalApplicationDatabaseRef set, invalid AppDB version ignored": {
			testedOm: NewOpsManagerBuilderDefault().
				SetName("om-test").
				SetAppDbVersion("not-a-version").
				SetExternalAppDBRef(ExternalAppDBRef{Name: "om-test-db", Kind: "MongoDB"}).
				Build(),
		},
		"externalApplicationDatabaseRef set, multi-cluster AppDB clusterSpecList ignored": {
			testedOm: NewOpsManagerBuilderDefault().
				SetName("om-test").
				SetAppDBTopology(ClusterTopologyMultiCluster).
				SetAppDBClusterSpecList(mdbv1.ClusterSpecList{
					{ClusterName: "dup", Members: 1},
					{ClusterName: "dup", Members: 1},
				}).
				SetExternalAppDBRef(ExternalAppDBRef{Name: "om-test-db", Kind: "MongoDB"}).
				Build(),
		},
		"externalApplicationDatabaseRef set and OM-level validators still run": {
			testedOm: NewOpsManagerBuilderDefault().
				SetName("om-test").
				SetVersion("4.4").
				SetExternalAppDBRef(ExternalAppDBRef{Name: "om-test-db", Kind: "MongoDB"}).
				Build(),
			expectedPart:         status.OpsManager,
			expectedErrorMessage: "'4.4' is an invalid value for spec.version: Ops Manager Status spec.version 4.4 is invalid",
		},
	}

	for testName := range tests {
		t.Run(testName, func(t *testing.T) {
			testConfig := tests[testName]
			part, err := testConfig.testedOm.ProcessValidationsOnReconcile()

			if testConfig.expectedErrorMessage != "" {
				require.NotNil(t, err)
				assert.Equal(t, testConfig.expectedPart, part)
				assert.Equal(t, testConfig.expectedErrorMessage, err.Error())
			} else {
				require.NoError(t, err)
				assert.Equal(t, status.None, part)
			}
		})
	}
}

func TestOpsManager_RunValidations_InvalidPreRelease(t *testing.T) {
	om := NewOpsManagerBuilder().SetVersion("3.5.0-1193-x86_64").SetAppDbVersion("4.4.4-ent").Build()
	version, err := versionutil.StringToSemverVersion(om.Spec.Version)
	assert.NoError(t, err)

	part, err := om.ProcessValidationsOnReconcile()
	assert.Equal(t, status.None, part)
	assert.NoError(t, err)
	assert.Equal(t, uint64(3), version.Major)
	assert.Equal(t, uint64(5), version.Minor)
	assert.Equal(t, uint64(0), version.Patch)
}

func TestWarnMonitoringAgentStartupParameters(t *testing.T) {
	om := NewOpsManagerBuilderDefault().Build()
	om.Spec.AppDB.MonitoringAgent.StartupParameters = mdbv1.StartupParameters{"key": "value"}

	results := om.RunValidations()

	warnings := warningsFromResults(results)
	assert.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "startupOptions is deprecated")
}

func TestWarnMonitoringAgentStartupParameters_NoWarnWhenEmpty(t *testing.T) {
	om := NewOpsManagerBuilderDefault().Build()

	results := om.RunValidations()

	assert.Empty(t, warningsFromResults(results))
}

func TestWarnBucketDerivedObjectLockSettings(t *testing.T) {
	tests := []struct {
		version       string
		backupEnabled bool
		wantWarning   bool
	}{
		{version: "8.0.28", backupEnabled: true, wantWarning: true},
		{version: "8.0.28", backupEnabled: false},
		{version: "9.0.1", backupEnabled: true},
		{version: "9.0.2", backupEnabled: true, wantWarning: true},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/backup=%t", tt.version, tt.backupEnabled), func(t *testing.T) {
			om := NewOpsManagerBuilderDefault().SetVersion(tt.version).
				AddS3SnapshotStore(S3Config{Name: "snapshot-lock", S3SecretRef: &SecretRef{Name: "s"}, ObjectLockEnabled: new(true)}).
				AddS3SnapshotStore(S3Config{Name: "snapshot-plain", S3SecretRef: &SecretRef{Name: "s"}}).
				AddS3OplogStoreConfig(S3Config{Name: "oplog-retention", S3SecretRef: &SecretRef{Name: "s"}, ObjectLockEnabled: new(true), ObjectRetentionMode: new("GOVERNANCE")}).
				Build()
			om.Spec.Backup.Enabled = tt.backupEnabled

			part, err := om.ProcessValidationsOnReconcile()
			require.NoError(t, err)
			assert.Equal(t, status.None, part)

			warnings := om.GetStatusWarnings(status.Backup)
			if !tt.wantWarning {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			warning := string(warnings[0])
			assert.Contains(t, warning, "deprecated")
			assert.Contains(t, warning, "s3Stores/snapshot-lock, s3OpLogStores/oplog-retention")
			assert.NotContains(t, warning, "snapshot-plain")
			assert.Contains(t, warning, "portableBackupEnabled: true")
		})
	}
}

func warningsFromResults(results []v1.ValidationResult) []string {
	var warnings []string
	for _, r := range results {
		if r.Level == v1.WarningLevel {
			warnings = append(warnings, r.Msg)
		}
	}
	return warnings
}
