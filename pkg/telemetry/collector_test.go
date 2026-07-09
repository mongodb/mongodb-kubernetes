package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1"
	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	userv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/user"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	mcov1 "github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/api/v1" //nolint:depguard
	mockClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
	"github.com/mongodb/mongodb-kubernetes/pkg/util/architectures"
)

const (
	testOperatorUUID           = "d05f3e84-8eb3-4eb4-a42a-9698a3350d46"
	testDatabaseStaticImage    = "static-image-mongodb-enterprise-server"
	testDatabaseNonStaticImage = "non-static-image"
)

func TestCollectDeploymentsSnapshot(t *testing.T) {
	tests := map[string]struct {
		objects                      []client.Object
		expectedEventsWithProperties []map[string]any
	}{
		"empty object list": {
			objects:                      []client.Object{},
			expectedEventsWithProperties: nil,
		},
		"single basic replicaset": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Security: &mdbv1.Security{
								Authentication: &mdbv1.Authentication{
									Enabled: true,
									Modes:   []mdbv1.AuthMode{util.X509, util.LDAP, util.OIDC, util.SCRAM},
									Agents: mdbv1.AgentAuthentication{
										Mode: util.SCRAM,
									},
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID: "60c005b9-1a87-49de-b7d6-5ef9382d808f",
					},
				},
			},
			expectedEventsWithProperties: []map[string]any{
				{
					"deploymentUID":            "60c005b9-1a87-49de-b7d6-5ef9382d808f",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           false,
					"type":                     "ReplicaSet",
					"IsRunningEnterpriseImage": false,
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
					"authenticationModeLDAP":   true,
					"authenticationModeOIDC":   true,
					"authenticationModeSCRAM":  true,
					"authenticationModeX509":   true,
					"authenticationAgentMode":  util.SCRAM,
				},
			},
		},
		"single basic multicluster replicaset": {
			objects: []client.Object{
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Security: &mdbv1.Security{
								Authentication: &mdbv1.Authentication{
									Enabled: true,
									Modes:   []mdbv1.AuthMode{util.SCRAM},
									Agents: mdbv1.AgentAuthentication{
										Mode: util.SCRAM,
									},
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID: "d5a53056-157a-4cda-96e9-fe48a9732990",
					},
				},
			},
			expectedEventsWithProperties: []map[string]any{
				{
					"databaseClusters":         float64(0),
					"deploymentUID":            "d5a53056-157a-4cda-96e9-fe48a9732990",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           true,
					"type":                     "ReplicaSet",
					"IsRunningEnterpriseImage": false,
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
					"authenticationModeSCRAM":  true,
					"authenticationAgentMode":  util.SCRAM,
				},
			},
		},
		"single basic opsmanager": {
			objects: []client.Object{
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						AppDB:    &omv1.AppDBSpec{},
						Topology: "Single",
					},
					ObjectMeta: metav1.ObjectMeta{
						UID: "7c338e30-8681-443d-aef4-ae4b17eb3a97",
					},
				},
			},
			expectedEventsWithProperties: []map[string]any{
				{
					"deploymentUID":            "7c338e30-8681-443d-aef4-ae4b17eb3a97",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           false,
					"type":                     "OpsManager",
					"IsRunningEnterpriseImage": true,
					"externalDomains":          ExternalDomainNone,
				},
			},
		},
		"architecture annotation test": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "c20a7cf1-a12d-4cee-a87e-7f61aa2bd878",
						Name: "test-rs-static",
						Annotations: map[string]string{
							architectures.ArchitectureAnnotation: string(architectures.Static),
						},
					},
				},
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "97822e48-fb51-4ba5-9993-26841b44a7a3",
						Name: "test-rs-non-static",
						Annotations: map[string]string{
							architectures.ArchitectureAnnotation: string(architectures.NonStatic),
						},
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "71368077-ea95-4564-acd6-09ec573fdf61",
						Name: "test-mrs-static",
						Annotations: map[string]string{
							architectures.ArchitectureAnnotation: string(architectures.Static),
						},
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "a8a28c8a-6226-44fc-a8cd-e66a6942ffbd",
						Name: "test-mrs-non-static",
						Annotations: map[string]string{
							architectures.ArchitectureAnnotation: string(architectures.NonStatic),
						},
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						AppDB:    &omv1.AppDBSpec{},
						Topology: "Single",
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:  "0d76d2c9-98cd-4a80-a565-ba038d223ed0",
						Name: "test-om-static",
						Annotations: map[string]string{
							architectures.ArchitectureAnnotation: string(architectures.Static),
						},
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						AppDB:    &omv1.AppDBSpec{},
						Topology: "Single",
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:  "399680c7-e929-44f6-8b82-9be96a5e5533",
						Name: "test-om-non-static",
						Annotations: map[string]string{
							architectures.ArchitectureAnnotation: string(architectures.NonStatic),
						},
					},
				},
			},
			expectedEventsWithProperties: []map[string]any{
				{
					"deploymentUID":            "c20a7cf1-a12d-4cee-a87e-7f61aa2bd878",
					"architecture":             string(architectures.Static),
					"IsRunningEnterpriseImage": true,
					"type":                     string(mdbv1.ReplicaSet),
					"isMultiCluster":           false,
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
					"operatorID":               testOperatorUUID,
				},
				{
					"deploymentUID":            "97822e48-fb51-4ba5-9993-26841b44a7a3",
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"type":                     string(mdbv1.ReplicaSet),
					"isMultiCluster":           false,
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
					"operatorID":               testOperatorUUID,
				},
				{
					"deploymentUID":            "71368077-ea95-4564-acd6-09ec573fdf61",
					"architecture":             string(architectures.Static),
					"IsRunningEnterpriseImage": true,
					"type":                     string(mdbv1.ReplicaSet),
					"isMultiCluster":           true,
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
					"operatorID":               testOperatorUUID,
					"databaseClusters":         float64(0),
				},
				{
					"deploymentUID":            "a8a28c8a-6226-44fc-a8cd-e66a6942ffbd",
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"type":                     string(mdbv1.ReplicaSet),
					"isMultiCluster":           true,
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
					"operatorID":               testOperatorUUID,
					"databaseClusters":         float64(0),
				},
				{
					"deploymentUID":            "0d76d2c9-98cd-4a80-a565-ba038d223ed0",
					"architecture":             string(architectures.Static),
					"IsRunningEnterpriseImage": true,
					"type":                     "OpsManager",
					"isMultiCluster":           false,
					"externalDomains":          ExternalDomainNone,
					"operatorID":               testOperatorUUID,
				},
				{
					"deploymentUID":            "399680c7-e929-44f6-8b82-9be96a5e5533",
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": true,
					"type":                     "OpsManager",
					"isMultiCluster":           false,
					"externalDomains":          ExternalDomainNone,
					"operatorID":               testOperatorUUID,
				},
			},
		},
		"multicluster test": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Topology:     mdbv1.ClusterTopologyMultiCluster,
						},
						ShardedClusterSpec: mdbv1.ShardedClusterSpec{
							ConfigSrvSpec: &mdbv1.ShardedClusterComponentSpec{
								ClusterSpecList: []mdbv1.ClusterSpecItem{
									{
										ClusterName: "cluster1",
										Members:     1,
									},
									{
										ClusterName: "cluster2",
										Members:     3,
									},
								},
							},
							MongosSpec: &mdbv1.ShardedClusterComponentSpec{
								ClusterSpecList: []mdbv1.ClusterSpecItem{
									{
										ClusterName: "cluster1",
										Members:     2,
									},
									{
										ClusterName: "cluster2",
										Members:     3,
									},
								},
							},
							ShardSpec: &mdbv1.ShardedClusterComponentSpec{
								ClusterSpecList: []mdbv1.ClusterSpecItem{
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
									{
										ClusterName: "cluster4",
										Members:     1,
									},
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "1a58636d-6c10-49c9-a9ee-7c0fe80ac80c",
						Name: "test-msc",
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
						},
						ClusterSpecList: []mdbv1.ClusterSpecItem{
							{
								ClusterName: "cluster1",
								Members:     1,
							},
							{
								ClusterName: "cluster2",
								Members:     3,
							},
							{
								ClusterName: "cluster3",
								Members:     3,
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "a31ab7a8-e5bd-480b-afcc-ac2eec9ce348",
						Name: "test-mrs",
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						AppDB: &omv1.AppDBSpec{
							ClusterSpecList: []mdbv1.ClusterSpecItem{
								{
									ClusterName: "cluster1",
									Members:     3,
								},
								{
									ClusterName: "cluster2",
									Members:     2,
								},
								{
									ClusterName: "cluster3",
									Members:     2,
								},
							},
							Topology: omv1.ClusterTopologyMultiCluster,
						},
						Topology: omv1.ClusterTopologyMultiCluster,
						ClusterSpecList: []omv1.ClusterSpecOMItem{
							{
								ClusterName: "cluster1",
								Members:     1,
							},
							{
								ClusterName: "cluster2",
								Members:     1,
							},
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:  "2b138678-4e4c-4be4-9877-16e6eaae279b",
						Name: "test-om-multi",
					},
				},
			},
			expectedEventsWithProperties: []map[string]any{
				{
					"deploymentUID":            "1a58636d-6c10-49c9-a9ee-7c0fe80ac80c",
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"databaseClusters":         float64(4),
					"isMultiCluster":           true,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
				},
				{
					"deploymentUID":            "a31ab7a8-e5bd-480b-afcc-ac2eec9ce348",
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"databaseClusters":         float64(3),
					"isMultiCluster":           true,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
				},
				{
					"deploymentUID":            "2b138678-4e4c-4be4-9877-16e6eaae279b",
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": true,
					"OmClusters":               float64(2),
					"appDBClusters":            float64(3),
					"isMultiCluster":           true,
					"operatorID":               testOperatorUUID,
					"type":                     "OpsManager",
					"externalDomains":          ExternalDomainNone,
				},
			},
		},
		"external domains test": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Topology:     mdbv1.ClusterTopologySingleCluster,
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "2c60ec7b-b233-4d98-97e6-b7c423c19e24",
						Name: "test-msc-external-domains-none",
					},
				},
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Topology:     mdbv1.ClusterTopologySingleCluster,
							ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
								ExternalDomain: new("some.default.domain"),
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "c7ccb57f-abd1-4944-8a99-02e5a79acf75",
						Name: "test-msc-external-domains-uniform",
					},
				},
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Topology:     mdbv1.ClusterTopologyMultiCluster,
							ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
								ExternalDomain: new("some.default.domain"),
							},
						},
						ShardedClusterSpec: mdbv1.ShardedClusterSpec{
							ConfigSrvSpec: &mdbv1.ShardedClusterComponentSpec{
								ClusterSpecList: []mdbv1.ClusterSpecItem{
									{
										ClusterName: "cluster1",
										Members:     1,
										ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
											ExternalDomain: new("cluster1.domain"),
										},
									},
									{
										ClusterName: "cluster2",
										Members:     3,
										ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
											ExternalDomain: new("cluster2.domain"),
										},
									},
								},
							},
							MongosSpec: &mdbv1.ShardedClusterComponentSpec{
								ClusterSpecList: []mdbv1.ClusterSpecItem{
									{
										ClusterName: "cluster1",
										Members:     2,
									},
									{
										ClusterName: "cluster2",
										Members:     3,
									},
								},
							},
							ShardSpec: &mdbv1.ShardedClusterComponentSpec{
								ClusterSpecList: []mdbv1.ClusterSpecItem{
									{
										ClusterName: "cluster1",
										Members:     1,
									},
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "7eed85ce-7a38-43ea-a338-6d959339c146",
						Name: "test-msc-external-domains-mixed",
					},
				},
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Topology:     mdbv1.ClusterTopologyMultiCluster,
						},
						ShardedClusterSpec: mdbv1.ShardedClusterSpec{
							ConfigSrvSpec: &mdbv1.ShardedClusterComponentSpec{
								ClusterSpecList: []mdbv1.ClusterSpecItem{
									{
										ClusterName: "cluster1",
										Members:     1,
										ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
											ExternalDomain: new("cluster1.domain"),
										},
									},
									{
										ClusterName: "cluster2",
										Members:     3,
										ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
											ExternalDomain: new("cluster2.domain"),
										},
									},
								},
							},
							MongosSpec: &mdbv1.ShardedClusterComponentSpec{
								ClusterSpecList: []mdbv1.ClusterSpecItem{
									{
										ClusterName: "cluster1",
										Members:     2,
									},
									{
										ClusterName: "cluster2",
										Members:     3,
									},
								},
							},
							ShardSpec: &mdbv1.ShardedClusterComponentSpec{
								ClusterSpecList: []mdbv1.ClusterSpecItem{
									{
										ClusterName: "cluster1",
										Members:     1,
									},
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "584515da-e797-48af-af7f-6561812c15f4",
						Name: "test-msc-external-domains-cluster-specific",
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
						},
						ClusterSpecList: []mdbv1.ClusterSpecItem{
							{
								ClusterName: "cluster1",
								Members:     1,
							},
							{
								ClusterName: "cluster2",
								Members:     3,
							},
							{
								ClusterName: "cluster3",
								Members:     3,
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "27b3d7cf-1f8b-434d-a002-ce85f7313507",
						Name: "test-mrs-external-domains-none",
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
								ExternalDomain: new("some.default.domain"),
							},
						},
						ClusterSpecList: []mdbv1.ClusterSpecItem{
							{
								ClusterName: "cluster1",
								Members:     1,
							},
							{
								ClusterName: "cluster2",
								Members:     3,
							},
							{
								ClusterName: "cluster3",
								Members:     3,
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "b050040e-7b53-4991-bae4-69663a523804",
						Name: "test-mrs-external-domains-uniform",
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
								ExternalDomain: new("some.default.domain"),
							},
						},
						ClusterSpecList: []mdbv1.ClusterSpecItem{
							{
								ClusterName: "cluster1",
								Members:     1,
								ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
									ExternalDomain: new("cluster1.domain"),
								},
							},
							{
								ClusterName: "cluster2",
								Members:     3,
								ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
									ExternalDomain: new("cluster2.domain"),
								},
							},
							{
								ClusterName: "cluster3",
								Members:     3,
								ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
									ExternalDomain: new("cluster3.domain"),
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "54427a32-1799-4a1b-b03f-a50484c09d2c",
						Name: "test-mrs-external-domains-mixed",
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
						},
						ClusterSpecList: []mdbv1.ClusterSpecItem{
							{
								ClusterName: "cluster1",
								Members:     1,
								ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
									ExternalDomain: new("cluster1.domain"),
								},
							},
							{
								ClusterName: "cluster2",
								Members:     3,
								ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
									ExternalDomain: new("cluster2.domain"),
								},
							},
							{
								ClusterName: "cluster3",
								Members:     3,
								ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
									ExternalDomain: new("cluster3.domain"),
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "fe6b6fad-51f2-4f98-8ddd-54ae24143ea6",
						Name: "test-mrs-external-domains-cluster-specific",
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						AppDB: &omv1.AppDBSpec{},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:  "5999bccb-d17d-4657-9ea6-ee9fa264d749",
						Name: "test-om-external-domains-none",
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						AppDB: &omv1.AppDBSpec{
							ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
								ExternalDomain: new("some.custom.domain"),
							},
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:  "95808355-09d8-4a50-909a-e96c91c99665",
						Name: "test-om-external-domains-uniform",
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						AppDB: &omv1.AppDBSpec{
							ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
								ExternalDomain: new("some.custom.domain"),
							},
							ClusterSpecList: []mdbv1.ClusterSpecItem{
								{
									ClusterName: "cluster1",
									Members:     3,
									ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
										ExternalDomain: new("cluster1.domain"),
									},
								},
								{
									ClusterName: "cluster2",
									Members:     2,
									ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
										ExternalDomain: new("cluster2.domain"),
									},
								},
								{
									ClusterName: "cluster3",
									Members:     2,
									ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
										ExternalDomain: new("cluster3.domain"),
									},
								},
							},
							Topology: omv1.ClusterTopologyMultiCluster,
						},
						Topology: omv1.ClusterTopologyMultiCluster,
						ClusterSpecList: []omv1.ClusterSpecOMItem{
							{
								ClusterName: "cluster1",
								Members:     1,
							},
							{
								ClusterName: "cluster2",
								Members:     1,
							},
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:  "34daced5-b4ae-418b-bf38-034667e676ca",
						Name: "test-om-external-domains-mixed",
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						AppDB: &omv1.AppDBSpec{
							ClusterSpecList: []mdbv1.ClusterSpecItem{
								{
									ClusterName: "cluster1",
									Members:     3,
									ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
										ExternalDomain: new("cluster1.domain"),
									},
								},
								{
									ClusterName: "cluster2",
									Members:     2,
									ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
										ExternalDomain: new("cluster2.domain"),
									},
								},
								{
									ClusterName: "cluster3",
									Members:     2,
									ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
										ExternalDomain: new("cluster3.domain"),
									},
								},
							},
							Topology: omv1.ClusterTopologyMultiCluster,
						},
						Topology: omv1.ClusterTopologyMultiCluster,
						ClusterSpecList: []omv1.ClusterSpecOMItem{
							{
								ClusterName: "cluster1",
								Members:     1,
							},
							{
								ClusterName: "cluster2",
								Members:     1,
							},
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:  "cb365427-27d7-46dd-af31-cec0dad21bf0",
						Name: "test-om-external-domains-cluster-specific",
					},
				},
			},
			expectedEventsWithProperties: []map[string]any{
				{
					"deploymentUID":            "2c60ec7b-b233-4d98-97e6-b7c423c19e24",
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
					"isMultiCluster":           false,
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "c7ccb57f-abd1-4944-8a99-02e5a79acf75",
					"externalDomains":          ExternalDomainUniform,
					"customRoles":              CustomRoleNone,
					"isMultiCluster":           false,
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "7eed85ce-7a38-43ea-a338-6d959339c146",
					"externalDomains":          ExternalDomainMixed,
					"customRoles":              CustomRoleNone,
					"isMultiCluster":           true,
					"databaseClusters":         float64(2),
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "584515da-e797-48af-af7f-6561812c15f4",
					"externalDomains":          ExternalDomainClusterSpecific,
					"customRoles":              CustomRoleNone,
					"isMultiCluster":           true,
					"databaseClusters":         float64(2),
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "27b3d7cf-1f8b-434d-a002-ce85f7313507",
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
					"isMultiCluster":           true,
					"databaseClusters":         float64(3),
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "b050040e-7b53-4991-bae4-69663a523804",
					"externalDomains":          ExternalDomainUniform,
					"customRoles":              CustomRoleNone,
					"isMultiCluster":           true,
					"databaseClusters":         float64(3),
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "54427a32-1799-4a1b-b03f-a50484c09d2c",
					"externalDomains":          ExternalDomainMixed,
					"customRoles":              CustomRoleNone,
					"isMultiCluster":           true,
					"databaseClusters":         float64(3),
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "fe6b6fad-51f2-4f98-8ddd-54ae24143ea6",
					"externalDomains":          ExternalDomainClusterSpecific,
					"customRoles":              CustomRoleNone,
					"isMultiCluster":           true,
					"databaseClusters":         float64(3),
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "5999bccb-d17d-4657-9ea6-ee9fa264d749",
					"externalDomains":          ExternalDomainNone,
					"isMultiCluster":           false,
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": true,
					"operatorID":               testOperatorUUID,
					"type":                     "OpsManager",
				},
				{
					"deploymentUID":            "95808355-09d8-4a50-909a-e96c91c99665",
					"externalDomains":          ExternalDomainUniform,
					"isMultiCluster":           false,
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": true,
					"operatorID":               testOperatorUUID,
					"type":                     "OpsManager",
				},
				{
					"deploymentUID":            "34daced5-b4ae-418b-bf38-034667e676ca",
					"externalDomains":          ExternalDomainMixed,
					"isMultiCluster":           true,
					"appDBClusters":            float64(3),
					"OmClusters":               float64(2),
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": true,
					"operatorID":               testOperatorUUID,
					"type":                     "OpsManager",
				},
				{
					"deploymentUID":            "cb365427-27d7-46dd-af31-cec0dad21bf0",
					"externalDomains":          ExternalDomainClusterSpecific,
					"isMultiCluster":           true,
					"appDBClusters":            float64(3),
					"OmClusters":               float64(2),
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": true,
					"operatorID":               testOperatorUUID,
					"type":                     "OpsManager",
				},
			},
		},
		"external appdb test": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Role:         "AppDB",
							Backup: &mdbv1.Backup{
								Mode: "enabled",
							},
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:       "ext-appdb-mdb-backup-none-uid",
						Name:      "om-ext-appdb-backup-none-db",
						Namespace: "test-ns",
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						Topology: "Single",
						ExternalAppDBRef: &omv1.ExternalAppDBRef{
							Name: "om-ext-appdb-backup-none-db",
							Kind: "MongoDB",
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:       "ext-appdb-om-backup-none-uid",
						Name:      "om-ext-appdb-backup-none",
						Namespace: "test-ns",
					},
				},
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Role:         "AppDB",
							ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
								ExternalDomain: new("some.custom.domain"),
							},
							Backup: &mdbv1.Backup{
								Mode: "disabled",
							},
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:       "ext-appdb-mdb-backup-uniform-uid",
						Name:      "om-ext-appdb-backup-uniform-db",
						Namespace: "test-ns",
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						Topology: "Single",
						ExternalAppDBRef: &omv1.ExternalAppDBRef{
							Name: "om-ext-appdb-backup-uniform-db",
							Kind: "MongoDB",
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:       "ext-appdb-om-backup-uniform-uid",
						Name:      "om-ext-appdb-backup-uniform",
						Namespace: "test-ns",
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Role:         "AppDB",
							Backup: &mdbv1.Backup{
								Mode: "enabled",
							},
						},
						ClusterSpecList: []mdbv1.ClusterSpecItem{
							{ClusterName: "cluster1", Members: 3},
							{ClusterName: "cluster2", Members: 3},
							{ClusterName: "cluster3", Members: 3},
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:       "ext-appdb-mdbm-clusters-uid",
						Name:      "om-ext-appdb-mdbm-clusters-db",
						Namespace: "test-ns",
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						Topology: "Single",
						ExternalAppDBRef: &omv1.ExternalAppDBRef{
							Name: "om-ext-appdb-mdbm-clusters-db",
							Kind: "MongoDBMultiCluster",
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:       "ext-appdb-om-mdbm-clusters-uid",
						Name:      "om-ext-appdb-mdbm-clusters",
						Namespace: "test-ns",
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Role:         "AppDB",
							ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{
								ExternalDomain: new("some.default.domain"),
							},
							Backup: &mdbv1.Backup{
								Mode: "terminated",
							},
						},
						ClusterSpecList: []mdbv1.ClusterSpecItem{
							{ClusterName: "cluster1", Members: 3, ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{ExternalDomain: new("cluster1.domain")}},
							{ClusterName: "cluster2", Members: 3, ExternalAccessConfiguration: &mdbv1.ExternalAccessConfiguration{ExternalDomain: new("cluster2.domain")}},
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:       "ext-appdb-mdbm-mixed-terminated-uid",
						Name:      "om-ext-appdb-mdbm-mixed-terminated-db",
						Namespace: "test-ns",
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						Topology: "Single",
						ExternalAppDBRef: &omv1.ExternalAppDBRef{
							Name: "om-ext-appdb-mdbm-mixed-terminated-db",
							Kind: "MongoDBMultiCluster",
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:       "ext-appdb-om-mdbm-mixed-terminated-uid",
						Name:      "om-ext-appdb-mdbm-mixed-terminated",
						Namespace: "test-ns",
					},
				},
				&omv1.MongoDBOpsManager{
					Spec: omv1.MongoDBOpsManagerSpec{
						Topology: "Single",
						ExternalAppDBRef: &omv1.ExternalAppDBRef{
							Name: "non-existent-db",
							Kind: "MongoDB",
						},
					},
					ObjectMeta: metav1.ObjectMeta{
						UID:       "ext-appdb-om-not-found-uid",
						Name:      "om-ext-appdb-not-found",
						Namespace: "test-ns",
					},
				},
			},
			expectedEventsWithProperties: []map[string]any{
				{
					"deploymentUID":            "ext-appdb-mdb-backup-none-uid",
					"role":                     "AppDB",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           false,
					"type":                     string(mdbv1.ReplicaSet),
					"IsRunningEnterpriseImage": false,
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
					"authenticationModeSCRAM":  true,
				},
				{
					"deploymentUID":            "ext-appdb-mdb-backup-uniform-uid",
					"role":                     "AppDB",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           false,
					"type":                     string(mdbv1.ReplicaSet),
					"IsRunningEnterpriseImage": false,
					"externalDomains":          ExternalDomainUniform,
					"customRoles":              CustomRoleNone,
					"authenticationModeSCRAM":  true,
				},
				{
					"deploymentUID":            "ext-appdb-mdbm-clusters-uid",
					"role":                     "AppDB",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           true,
					"type":                     string(mdbv1.ReplicaSet),
					"IsRunningEnterpriseImage": false,
					"externalDomains":          ExternalDomainNone,
					"customRoles":              CustomRoleNone,
					"authenticationModeSCRAM":  true,
					"databaseClusters":         float64(3),
				},
				{
					"deploymentUID":            "ext-appdb-om-backup-none-uid",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           false,
					"type":                     "OpsManager",
					"IsRunningEnterpriseImage": true,
					"externalAppDB":            "MongoDB",
					"appDBBackupMode":          "enabled",
					"externalDomains":          ExternalDomainNone,
				},
				{
					"deploymentUID":            "ext-appdb-om-backup-uniform-uid",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           false,
					"type":                     "OpsManager",
					"IsRunningEnterpriseImage": true,
					"externalAppDB":            "MongoDB",
					"appDBBackupMode":          "disabled",
					"externalDomains":          ExternalDomainUniform,
				},
				{
					"deploymentUID":            "ext-appdb-om-mdbm-clusters-uid",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           false,
					"type":                     "OpsManager",
					"IsRunningEnterpriseImage": true,
					"externalAppDB":            "MongoDBMultiCluster",
					"appDBBackupMode":          "enabled",
					"externalDomains":          ExternalDomainNone,
					"appDBClusters":            float64(3),
				},
				{
					"deploymentUID":            "ext-appdb-mdbm-mixed-terminated-uid",
					"role":                     "AppDB",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           true,
					"type":                     string(mdbv1.ReplicaSet),
					"IsRunningEnterpriseImage": false,
					"externalDomains":          ExternalDomainMixed,
					"customRoles":              CustomRoleNone,
					"authenticationModeSCRAM":  true,
					"databaseClusters":         float64(2),
				},
				{
					"deploymentUID":            "ext-appdb-om-mdbm-mixed-terminated-uid",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           false,
					"type":                     "OpsManager",
					"IsRunningEnterpriseImage": true,
					"externalAppDB":            "MongoDBMultiCluster",
					"appDBBackupMode":          "terminated",
					"externalDomains":          ExternalDomainMixed,
					"appDBClusters":            float64(2),
				},
				{
					"deploymentUID":            "ext-appdb-om-not-found-uid",
					"operatorID":               testOperatorUUID,
					"architecture":             string(architectures.NonStatic),
					"isMultiCluster":           false,
					"type":                     "OpsManager",
					"IsRunningEnterpriseImage": true,
					"externalAppDB":            "MongoDB",
				},
			},
		},
		"custom roles test": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Security:     &mdbv1.Security{},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "be4bacfc-fb41-4e29-b7d1-712460ed908c",
						Name: "test-rs-no-roles",
					},
				},
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Security: &mdbv1.Security{
								Roles: []mdbv1.MongoDBRole{
									{
										Role: "test-role1",
										Db:   "admin",
										Privileges: []mdbv1.Privilege{
											{
												Actions: []string{"action1", "action2"},
											},
										},
									},
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "c20a7cf1-a12d-4cee-a87e-7f61aa2bd878",
						Name: "test-rs-embedded-roles",
					},
				},
				&mdbv1.MongoDB{
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Security: &mdbv1.Security{
								RoleRefs: []mdbv1.MongoDBRoleRef{
									{
										Name: "test-role",
										Kind: "ClusterMongoDBRole",
									},
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "97822e48-fb51-4ba5-9993-26841b44a7a3",
						Name: "test-rs-ref-roles",
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "17e352f7-dcd1-4bfa-bc12-a2f4e637477b",
						Name: "test-mrs-no-roles",
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Security: &mdbv1.Security{
								Roles: []mdbv1.MongoDBRole{
									{
										Role: "test-role1",
										Db:   "admin",
										Privileges: []mdbv1.Privilege{
											{
												Actions: []string{"action1", "action2"},
											},
										},
									},
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "71368077-ea95-4564-acd6-09ec573fdf61",
						Name: "test-mrs-embedded-roles",
					},
				},
				&mdbmulti.MongoDBMultiCluster{
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Security: &mdbv1.Security{
								RoleRefs: []mdbv1.MongoDBRoleRef{
									{
										Name: "test-role",
										Kind: "ClusterMongoDBRole",
									},
								},
							},
						},
					}, ObjectMeta: metav1.ObjectMeta{
						UID:  "a8a28c8a-6226-44fc-a8cd-e66a6942ffbd",
						Name: "test-mrs-ref-roles",
					},
				},
			},
			expectedEventsWithProperties: []map[string]any{
				{
					"deploymentUID":            "be4bacfc-fb41-4e29-b7d1-712460ed908c",
					"customRoles":              CustomRoleNone,
					"externalDomains":          ExternalDomainNone,
					"isMultiCluster":           false,
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "c20a7cf1-a12d-4cee-a87e-7f61aa2bd878",
					"customRoles":              CustomRoleEmbedded,
					"externalDomains":          ExternalDomainNone,
					"isMultiCluster":           false,
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "97822e48-fb51-4ba5-9993-26841b44a7a3",
					"customRoles":              CustomRoleReferenced,
					"externalDomains":          ExternalDomainNone,
					"isMultiCluster":           false,
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "17e352f7-dcd1-4bfa-bc12-a2f4e637477b",
					"customRoles":              CustomRoleNone,
					"databaseClusters":         float64(0),
					"externalDomains":          ExternalDomainNone,
					"isMultiCluster":           true,
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "71368077-ea95-4564-acd6-09ec573fdf61",
					"customRoles":              CustomRoleEmbedded,
					"databaseClusters":         float64(0),
					"externalDomains":          ExternalDomainNone,
					"isMultiCluster":           true,
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
				{
					"deploymentUID":            "a8a28c8a-6226-44fc-a8cd-e66a6942ffbd",
					"customRoles":              CustomRoleReferenced,
					"databaseClusters":         float64(0),
					"externalDomains":          ExternalDomainNone,
					"isMultiCluster":           true,
					"architecture":             string(architectures.NonStatic),
					"IsRunningEnterpriseImage": false,
					"operatorID":               testOperatorUUID,
					"type":                     string(mdbv1.ReplicaSet),
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			k8sClient := mock.NewEmptyFakeClientBuilder().WithObjects(test.objects...).Build()
			mgr := mockClient.NewManagerWithClient(k8sClient)

			ctx := context.Background()

			beforeCallTimestamp := time.Now()
			events := collectDeploymentsSnapshot(ctx, mgr, testOperatorUUID, testDatabaseStaticImage, testDatabaseNonStaticImage, architectures.NonStatic)
			afterCallTimestamp := time.Now()

			require.Len(t, events, len(test.expectedEventsWithProperties), "expected and collected events count don't match")
			for _, expectedEventWithProperties := range test.expectedEventsWithProperties {
				deploymentUID := expectedEventWithProperties["deploymentUID"]
				event := findEventWithDeploymentUID(events, deploymentUID.(string))
				require.NotNil(t, "could not find event with deploymentUID %s", deploymentUID)

				assert.Equal(t, Deployments, event.Source)
				require.NotNilf(t, event.Timestamp, "event timestamp is nil for %s deployment", deploymentUID)
				assert.LessOrEqual(t, beforeCallTimestamp, event.Timestamp)
				assert.GreaterOrEqual(t, afterCallTimestamp, event.Timestamp)

				assert.Equal(t, expectedEventWithProperties, event.Properties)
			}
		})
	}
}

func findEventWithDeploymentUID(events []Event, deploymentUID string) *Event {
	for _, event := range events {
		if event.Properties["deploymentUID"] == deploymentUID {
			return &event
		}
	}

	return nil
}

type MockClient struct {
	client.Client
	MockList func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error
	MockGet  func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error
}

func (m *MockClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return m.MockList(ctx, list, opts...)
}

func (m *MockClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return m.MockGet(ctx, key, obj, opts...)
}

func communityItemWithMongodImage(uid, name, image string) mcov1.MongoDBCommunity {
	item := mcov1.MongoDBCommunity{
		ObjectMeta: metav1.ObjectMeta{
			UID:  types.UID(uid),
			Name: name,
		},
	}
	if image != "" {
		item.Spec.StatefulSetConfiguration = v1.StatefulSetConfiguration{
			SpecWrapper: v1.StatefulSetSpecWrapper{
				Spec: appsv1.StatefulSetSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "mongod", Image: image},
							},
						},
					},
				},
			},
		}
	}
	return item
}

func TestAddCommunityEvents(t *testing.T) {
	operatorUUID := "test-operator-uuid"
	now := time.Now()

	testCases := []struct {
		name         string
		items        []mcov1.MongoDBCommunity
		isEnterprise []bool
	}{
		{
			name: "No container image override defaults to community (not enterprise)",
			items: []mcov1.MongoDBCommunity{
				communityItemWithMongodImage("community-1", "test-community-1", ""),
				communityItemWithMongodImage("community-2", "test-community-2", ""),
			},
			isEnterprise: []bool{false, false},
		},
		{
			name: "Explicit enterprise image override reports enterprise",
			items: []mcov1.MongoDBCommunity{
				communityItemWithMongodImage("community-1", "test-community-1", "mongodb-enterprise-server:7.0"),
				communityItemWithMongodImage("community-2", "test-community-2", "mongodb-enterprise-server:7.0"),
			},
			isEnterprise: []bool{true, true},
		},
		{
			name: "Explicit community image override reports non-enterprise",
			items: []mcov1.MongoDBCommunity{
				communityItemWithMongodImage("community-1", "test-community-1", "mongodb-community-server:7.0"),
				communityItemWithMongodImage("community-2", "test-community-2", "mongodb-community-server:7.0"),
			},
			isEnterprise: []bool{false, false},
		},
		{
			name: "Mixed: one enterprise override, one default",
			items: []mcov1.MongoDBCommunity{
				communityItemWithMongodImage("community-1", "test-community-1", "mongodb-enterprise-server:7.0"),
				communityItemWithMongodImage("community-2", "test-community-2", ""),
			},
			isEnterprise: []bool{true, false},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			communityList := &mcov1.MongoDBCommunityList{Items: tc.items}

			mc := &MockClient{
				MockList: func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
					if l, ok := list.(*mcov1.MongoDBCommunityList); ok {
						*l = *communityList
					}
					return nil
				},
			}

			events := addCommunityEvents(context.Background(), mc, operatorUUID, now)

			assert.Len(t, events, len(tc.items), "Should return one event per community resource")
			for i, event := range events {
				assert.Equal(t, now, event.Timestamp)
				assert.Equal(t, Deployments, event.Source)
				assert.Equal(t, string(tc.items[i].UID), event.Properties["deploymentUID"])
				assert.Equal(t, operatorUUID, event.Properties["operatorID"])
				assert.Equal(t, false, event.Properties["isMultiCluster"])
				assert.Equal(t, "Community", event.Properties["type"])
				assert.Equal(t, tc.isEnterprise[i], event.Properties["IsRunningEnterpriseImage"])
			}
		})
	}

	t.Run("With list error", func(t *testing.T) {
		mc := &MockClient{
			MockList: func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				return errors.New("list error")
			},
		}
		events := addCommunityEvents(context.Background(), mc, operatorUUID, now)
		assert.Empty(t, events, "Should return empty slice on list error")
	})

	t.Run("With empty list", func(t *testing.T) {
		mc := &MockClient{
			MockList: func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
				if l, ok := list.(*mcov1.MongoDBCommunityList); ok {
					*l = mcov1.MongoDBCommunityList{}
				}
				return nil
			},
		}
		events := addCommunityEvents(context.Background(), mc, operatorUUID, now)
		assert.Empty(t, events, "Should return empty slice for empty community list")
	})
}

func TestAddSearchEvents(t *testing.T) {
	operatorUUID := "test-operator-uuid"
	now := time.Now()

	mdbStatic := &mdbv1.MongoDB{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "mdb-static", Annotations: map[string]string{architectures.ArchitectureAnnotation: string(architectures.Static)}}}
	mdbNonStatic := &mdbv1.MongoDB{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "mdb-nonstatic", Annotations: map[string]string{architectures.ArchitectureAnnotation: string(architectures.NonStatic)}}}
	community := &mcov1.MongoDBCommunity{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "community-db"}}

	testCases := []struct {
		name        string
		searchItems []searchv1.MongoDBSearch
		events      []SearchDeploymentUsageSnapshotProperties
		sources     map[reflect.Type][]client.Object
	}{
		{
			name: "External source",
			searchItems: []searchv1.MongoDBSearch{
				{ObjectMeta: metav1.ObjectMeta{UID: types.UID("search-external"), Name: "search-external", Namespace: "default"}, Spec: searchv1.MongoDBSearchSpec{Source: &searchv1.MongoDBSource{ExternalMongoDBSource: &searchv1.ExternalMongoDBSource{}}}},
			},
			events: []SearchDeploymentUsageSnapshotProperties{{
				DeploymentUsageSnapshotProperties: DeploymentUsageSnapshotProperties{
					DeploymentUID:            "search-external",
					OperatorID:               operatorUUID,
					Architecture:             "external",
					IsMultiCluster:           false,
					Type:                     "Search",
					IsRunningEnterpriseImage: false,
				},
			}},
		},
		{
			name: "Enterprise static and non-static",
			searchItems: []searchv1.MongoDBSearch{
				{ObjectMeta: metav1.ObjectMeta{UID: types.UID("search-static"), Name: "search-static", Namespace: "default"}, Spec: searchv1.MongoDBSearchSpec{Source: &searchv1.MongoDBSource{MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: "mdb-static"}}}},
				{ObjectMeta: metav1.ObjectMeta{UID: types.UID("search-nonstatic"), Name: "search-nonstatic", Namespace: "default"}, Spec: searchv1.MongoDBSearchSpec{Source: &searchv1.MongoDBSource{MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: "mdb-nonstatic"}}}},
			},
			events: []SearchDeploymentUsageSnapshotProperties{
				{
					DeploymentUsageSnapshotProperties: DeploymentUsageSnapshotProperties{
						DeploymentUID:            "search-static",
						OperatorID:               operatorUUID,
						Architecture:             string(architectures.Static),
						IsMultiCluster:           false,
						Type:                     "Search",
						IsRunningEnterpriseImage: true,
					},
				},
				{
					DeploymentUsageSnapshotProperties: DeploymentUsageSnapshotProperties{
						DeploymentUID:            "search-nonstatic",
						OperatorID:               operatorUUID,
						Architecture:             string(architectures.NonStatic),
						IsMultiCluster:           false,
						Type:                     "Search",
						IsRunningEnterpriseImage: true,
					},
				},
			},
			sources: map[reflect.Type][]client.Object{
				reflect.TypeFor[*mdbv1.MongoDB](): {mdbStatic, mdbNonStatic},
			},
		},
		{
			name: "Community source",
			searchItems: []searchv1.MongoDBSearch{
				{ObjectMeta: metav1.ObjectMeta{UID: types.UID("search-community"), Name: "search-community", Namespace: "default"}, Spec: searchv1.MongoDBSearchSpec{Source: &searchv1.MongoDBSource{MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: "community-db"}}}},
			},
			events: []SearchDeploymentUsageSnapshotProperties{{
				DeploymentUsageSnapshotProperties: DeploymentUsageSnapshotProperties{
					DeploymentUID:            "search-community",
					OperatorID:               operatorUUID,
					Architecture:             "static",
					IsMultiCluster:           false,
					Type:                     "Search",
					IsRunningEnterpriseImage: false,
				},
			}},
			sources: map[reflect.Type][]client.Object{
				reflect.TypeFor[*mcov1.MongoDBCommunity](): {community},
			},
		},
		{
			name: "Auto embedding",
			searchItems: []searchv1.MongoDBSearch{
				{
					ObjectMeta: metav1.ObjectMeta{UID: types.UID("search-auto-embedding-enabled"), Name: "search-auto-embedding-enabled", Namespace: "default"},
					Spec: searchv1.MongoDBSearchSpec{
						Source:        &searchv1.MongoDBSource{MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: "mdb-static"}},
						AutoEmbedding: &searchv1.EmbeddingConfig{},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{UID: types.UID("search-auto-embedding-disabled"), Name: "search-auto-embedding-disabled", Namespace: "default"},
					Spec: searchv1.MongoDBSearchSpec{
						Source: &searchv1.MongoDBSource{MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: "mdb-nonstatic"}},
					},
				},
			},
			events: []SearchDeploymentUsageSnapshotProperties{
				{
					DeploymentUsageSnapshotProperties: DeploymentUsageSnapshotProperties{
						DeploymentUID:            "search-auto-embedding-enabled",
						OperatorID:               operatorUUID,
						Architecture:             string(architectures.Static),
						IsMultiCluster:           false,
						Type:                     "Search",
						IsRunningEnterpriseImage: true,
					},
					IsAutoEmbeddingEnabled: true,
				},
				{
					DeploymentUsageSnapshotProperties: DeploymentUsageSnapshotProperties{
						DeploymentUID:            "search-auto-embedding-disabled",
						OperatorID:               operatorUUID,
						Architecture:             string(architectures.NonStatic),
						IsMultiCluster:           false,
						Type:                     "Search",
						IsRunningEnterpriseImage: true,
					},
					IsAutoEmbeddingEnabled: false,
				},
			},
			sources: map[reflect.Type][]client.Object{
				reflect.TypeFor[*mdbv1.MongoDB](): {mdbStatic, mdbNonStatic},
			},
		},
		{
			name: "Missing underlying resource (skipped)",
			searchItems: []searchv1.MongoDBSearch{
				{ObjectMeta: metav1.ObjectMeta{UID: types.UID("search-missing"), Name: "search-missing", Namespace: "default"}, Spec: searchv1.MongoDBSearchSpec{Source: &searchv1.MongoDBSource{MongoDBResourceRef: &userv1.MongoDBResourceRef{Name: "does-not-exist"}}}},
			},
			events: []SearchDeploymentUsageSnapshotProperties{},
		},
		{
			name:        "No search resources",
			searchItems: []searchv1.MongoDBSearch{},
			events:      []SearchDeploymentUsageSnapshotProperties{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mc := &MockClient{
				MockList: func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
					if l, ok := list.(*searchv1.MongoDBSearchList); ok {
						*l = searchv1.MongoDBSearchList{Items: tc.searchItems}
					}
					return nil
				},
				MockGet: func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					objects := tc.sources[reflect.TypeOf(obj)]
					for _, o := range objects {
						if o.GetName() == key.Name && o.GetNamespace() == key.Namespace {
							// copy the arranged object into the obj pointer like controller-runtime's pkg/client/fake does
							bytes, _ := json.Marshal(o)
							json.Unmarshal(bytes, obj)
							return nil
						}
					}

					return errors.New("not found")
				},
			}

			events := addSearchEvents(context.Background(), mc, operatorUUID, architectures.NonStatic, now)
			expectedEvents := make([]Event, len(tc.events))
			for i, event := range tc.events {
				expectedEvents[i] = *createEvent(event, now, Deployments)
			}

			assert.ElementsMatch(t, expectedEvents, events, "Should return the expected events")
		})
	}
}

func TestCollectOperatorSnapshot(t *testing.T) {
	tests := map[string]struct {
		memberClusterMap map[string]ConfigClient
		expectedProps    OperatorUsageSnapshotProperties
	}{
		"single cluster (yaml install)": {
			memberClusterMap: map[string]ConfigClient{},
			expectedProps: OperatorUsageSnapshotProperties{
				OperatorID:           testOperatorUUID,
				OperatorType:         MEKO,
				OperatorArchitecture: runtime.GOARCH,
				OperatorOS:           runtime.GOOS,
				OperatorInstaller:    "yaml",
			},
		},
		"single cluster (helm install)": {
			memberClusterMap: map[string]ConfigClient{},
			expectedProps: OperatorUsageSnapshotProperties{
				OperatorID:           testOperatorUUID,
				OperatorType:         MEKO,
				OperatorArchitecture: runtime.GOARCH,
				OperatorOS:           runtime.GOOS,
				OperatorInstaller:    "helm",
			},
		},
		"single cluster (no installer)": {
			memberClusterMap: map[string]ConfigClient{},
			expectedProps: OperatorUsageSnapshotProperties{
				OperatorID:           testOperatorUUID,
				OperatorType:         MEKO,
				OperatorArchitecture: runtime.GOARCH,
				OperatorOS:           runtime.GOOS,
			},
		},
		"multi cluster (olm install)": {
			memberClusterMap: map[string]ConfigClient{
				"cluster1": &mockConfigClient{clusterUUID: "cluster-uuid-1"},
				"cluster2": &mockConfigClient{clusterUUID: "cluster-uuid-2"},
			},
			expectedProps: OperatorUsageSnapshotProperties{
				OperatorID:           testOperatorUUID,
				OperatorType:         MEKO,
				OperatorArchitecture: runtime.GOARCH,
				OperatorOS:           runtime.GOOS,
				OperatorInstaller:    "olm",
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			kubeSystemNamespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "kube-system",
					UID:  types.UID("operator-cluster-uuid"),
				},
			}

			k8sClient := mock.NewEmptyFakeClientBuilder().WithObjects(kubeSystemNamespace).Build()
			mgr := mockClient.NewManagerWithClient(k8sClient)

			ctx := context.Background()

			events := collectOperatorSnapshot(ctx, test.memberClusterMap, mgr, testOperatorUUID, test.expectedProps.OperatorInstaller, DefaultKubeTimeout)

			require.Len(t, events, 1, "expected exactly one operator event")
			event := events[0]

			assert.Equal(t, Operators, event.Source)
			require.NotNil(t, event.Timestamp, "event timestamp is nil")

			assert.Equal(t, runtime.GOARCH, event.Properties["operatorArchitecture"])
			assert.Equal(t, runtime.GOOS, event.Properties["operatorOS"])
			assert.Equal(t, testOperatorUUID, event.Properties["operatorID"])
			assert.Equal(t, string(MEKO), event.Properties["operatorType"])
			assert.Equal(t, test.expectedProps.OperatorInstaller, event.Properties["operatorInstaller"])

			assert.Contains(t, event.Properties, "kubernetesClusterID")
			assert.Contains(t, event.Properties, "kubernetesClusterIDs")
			assert.Contains(t, event.Properties, "operatorVersion")
		})
	}
}

// mockConfigClient is a simple mock implementation of ConfigClient for testing
type mockConfigClient struct {
	clusterUUID string
}

func (m *mockConfigClient) GetConfig() *rest.Config {
	return &rest.Config{}
}

func (m *mockConfigClient) GetAPIReader() client.Reader {
	uuid := m.clusterUUID
	if uuid == "" {
		uuid = "default-cluster-uuid"
	}

	kubeSystemNamespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kube-system",
			UID:  types.UID(uuid),
		},
	}

	k8sClient := mock.NewEmptyFakeClientBuilder().WithObjects(kubeSystemNamespace).Build()
	return k8sClient
}

func TestCollectDeploymentsSnapshotMigration(t *testing.T) {
	startedAt := time.Now().Add(-10 * time.Minute)
	completedAt := time.Now().Add(-2 * time.Minute)

	tests := map[string]struct {
		objects           []client.Object
		totalEvents       int
		migrationUID      string
		validateMigration func(t *testing.T, props map[string]any)
		validateAll       func(t *testing.T, events []Event)
	}{
		"no migration conditions": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					ObjectMeta: metav1.ObjectMeta{Name: "no-migration", UID: "no-migration-uid"},
					Spec:       mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{ResourceType: mdbv1.ReplicaSet}},
				},
			},
			totalEvents:  1,
			migrationUID: "no-migration-uid",
			validateMigration: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.NotContains(t, props, "migrationPhase")
				assert.NotContains(t, props, "migrationStartedAt")
				assert.NotContains(t, props, "externalMembersCount")
			},
		},
		"active migration InProgress": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					ObjectMeta: metav1.ObjectMeta{Name: "active-migration", UID: "active-migration-uid"},
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
						},
						ExternalMembers: []mdbv1.ExternalMember{
							{ProcessName: "rs0/vm1:27017", Hostname: "vm1:27017", Type: "mongod"},
							{ProcessName: "rs0/vm2:27017", Hostname: "vm2:27017", Type: "mongod"},
						},
					},
					Status: mdbv1.MongoDbStatus{
						Conditions: []metav1.Condition{
							{
								Type:               "Migrating",
								Status:             metav1.ConditionTrue,
								Reason:             "InProgress",
								LastTransitionTime: metav1.Time{Time: startedAt},
							},
						},
					},
				},
			},
			totalEvents:  1,
			migrationUID: "active-migration-uid",
			validateMigration: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "InProgress", props["migrationPhase"])
				assert.Equal(t, float64(2), props["externalMembersCount"])
				assert.Equal(t, startedAt.UTC().Format(time.RFC3339), props["migrationStartedAt"],
					"startedAt must be the exact condition transition instant, since duration is derived from it downstream")
				assert.NotContains(t, props, "migrationCompletedAt")
				assert.NotContains(t, props, "migrationDurationSeconds")
			},
		},
		"active migration Extending": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					ObjectMeta: metav1.ObjectMeta{Name: "extending", UID: "extending-uid"},
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
						},
						ExternalMembers: []mdbv1.ExternalMember{
							{ProcessName: "rs0/vm1:27017", Hostname: "vm1:27017", Type: "mongod"},
						},
					},
					Status: mdbv1.MongoDbStatus{
						Conditions: []metav1.Condition{
							{
								Type:               "Migrating",
								Status:             metav1.ConditionTrue,
								Reason:             "Extending",
								LastTransitionTime: metav1.Time{Time: startedAt},
							},
						},
					},
				},
			},
			totalEvents:  1,
			migrationUID: "extending-uid",
			validateMigration: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "Extending", props["migrationPhase"])
				assert.Equal(t, float64(1), props["externalMembersCount"])
			},
		},
		"completed migration": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					ObjectMeta: metav1.ObjectMeta{Name: "completed", UID: "completed-uid"},
					Spec:       mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{ResourceType: mdbv1.ReplicaSet}},
					Status: mdbv1.MongoDbStatus{
						Conditions: []metav1.Condition{
							{
								Type:               "Migrating",
								Status:             metav1.ConditionFalse,
								Reason:             "MigrationComplete",
								LastTransitionTime: metav1.Time{Time: completedAt},
							},
						},
					},
				},
			},
			totalEvents:  1,
			migrationUID: "completed-uid",
			validateMigration: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "MigrationComplete", props["migrationPhase"])
				assert.Equal(t, completedAt.UTC().Format(time.RFC3339), props["migrationCompletedAt"])
				// The True->False transition re-stamps LastTransitionTime, so the start is not
				// recoverable here; it comes from an earlier active snapshot.
				assert.NotContains(t, props, "migrationStartedAt")
				assert.NotContains(t, props, "migrationDurationSeconds")
				assert.Equal(t, float64(0), props["externalMembersCount"])
			},
		},
		"dry run Validating carries a start": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					ObjectMeta: metav1.ObjectMeta{Name: "validating", UID: "validating-uid"},
					Spec: mdbv1.MongoDbSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{ResourceType: mdbv1.ReplicaSet},
						ExternalMembers: []mdbv1.ExternalMember{
							{ProcessName: "rs0/vm1:27017", Hostname: "vm1:27017", Type: "mongod"},
						},
					},
					Status: mdbv1.MongoDbStatus{
						Conditions: []metav1.Condition{
							{
								Type:               "Migrating",
								Status:             metav1.ConditionTrue,
								Reason:             "Validating",
								LastTransitionTime: metav1.Time{Time: startedAt},
							},
						},
					},
				},
			},
			totalEvents:  1,
			migrationUID: "validating-uid",
			validateMigration: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "Validating", props["migrationPhase"])
				assert.Equal(t, startedAt.UTC().Format(time.RFC3339), props["migrationStartedAt"])
				assert.Equal(t, float64(1), props["externalMembersCount"])
			},
		},
		"False with a non-Complete reason emits nothing": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					ObjectMeta: metav1.ObjectMeta{Name: "other-false", UID: "other-false-uid"},
					Spec:       mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{ResourceType: mdbv1.ReplicaSet}},
					Status: mdbv1.MongoDbStatus{
						Conditions: []metav1.Condition{
							{
								Type:               "Migrating",
								Status:             metav1.ConditionFalse,
								Reason:             "SomeFutureReason",
								LastTransitionTime: metav1.Time{Time: completedAt},
							},
						},
					},
				},
			},
			totalEvents:  1,
			migrationUID: "other-false-uid",
			validateMigration: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.NotContains(t, props, "migrationPhase")
				assert.NotContains(t, props, "migrationCompletedAt")
				assert.NotContains(t, props, "externalMembersCount")
			},
		},
		"mixed resources: one migrating, one not": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					ObjectMeta: metav1.ObjectMeta{Name: "migrating", UID: "migrating-uid"},
					Spec:       mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{ResourceType: mdbv1.ReplicaSet}},
					Status: mdbv1.MongoDbStatus{
						Conditions: []metav1.Condition{
							{
								Type:               "Migrating",
								Status:             metav1.ConditionTrue,
								Reason:             "Pruning",
								LastTransitionTime: metav1.Time{Time: startedAt},
							},
						},
					},
				},
				&mdbv1.MongoDB{
					ObjectMeta: metav1.ObjectMeta{Name: "not-migrating", UID: "not-migrating-uid"},
					Spec:       mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{ResourceType: mdbv1.ReplicaSet}},
				},
			},
			totalEvents:  2,
			migrationUID: "migrating-uid",
			validateMigration: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "Pruning", props["migrationPhase"])
			},
			validateAll: func(t *testing.T, events []Event) {
				t.Helper()
				nonMigrating := findEventWithDeploymentUID(events, "not-migrating-uid")
				require.NotNil(t, nonMigrating, "non-migrating resource should still produce a deployment event")
				assert.NotContains(t, nonMigrating.Properties, "migrationPhase")
				assert.NotContains(t, nonMigrating.Properties, "externalMembersCount")
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			k8sClient := mock.NewEmptyFakeClientBuilder().WithObjects(tc.objects...).Build()
			mgr := mockClient.NewManagerWithClient(k8sClient)

			events := collectDeploymentsSnapshot(context.Background(), mgr, testOperatorUUID, testDatabaseStaticImage, testDatabaseNonStaticImage, architectures.NonStatic)

			require.Len(t, events, tc.totalEvents)
			if tc.validateMigration != nil {
				event := findEventWithDeploymentUID(events, tc.migrationUID)
				require.NotNilf(t, event, "event with deploymentUID %s not found", tc.migrationUID)
				assert.Equal(t, Deployments, event.Source)
				tc.validateMigration(t, event.Properties)
			}
			if tc.validateAll != nil {
				tc.validateAll(t, events)
			}
		})
	}
}

func TestCollectDeploymentsSnapshotManagedCertificate(t *testing.T) {
	issuer := &mdbv1.IssuerRef{Name: "user-issuer"}

	tests := map[string]struct {
		objects  []client.Object
		validate func(t *testing.T, props map[string]any)
	}{
		"managedCertificate not set reports nothing": {
			objects: []client.Object{
				mdbWithManagedCertificate("no-managed-cert", nil),
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.NotContains(t, props, "managedCertificateIssuers")
			},
		},
		"empty managedCertificate block reports no user issuer": {
			objects: []client.Object{
				mdbWithManagedCertificate("self-signed", &mdbv1.ManagedCertificate{}),
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "bothOperatorManaged", props["managedCertificateIssuers"])
				assert.NotContains(t, props, "managedCertificateServerDurationSeconds")
				assert.NotContains(t, props, "managedCertificateServerRenewBeforeSeconds")
				assert.NotContains(t, props, "managedCertificateClientDurationSeconds")
				assert.NotContains(t, props, "managedCertificateClientRenewBeforeSeconds")
			},
		},
		"server issuer only": {
			objects: []client.Object{
				mdbWithManagedCertificate("server-issuer", &mdbv1.ManagedCertificate{
					Server: &mdbv1.CertificateConfig{IssuerRef: issuer},
				}),
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "serverUserConfigured", props["managedCertificateIssuers"])
			},
		},
		"client issuer only": {
			objects: []client.Object{
				mdbWithManagedCertificate("client-issuer", &mdbv1.ManagedCertificate{
					Client: &mdbv1.CertificateConfig{IssuerRef: issuer},
				}),
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "clientUserConfigured", props["managedCertificateIssuers"])
			},
		},
		"both issuers": {
			objects: []client.Object{
				mdbWithManagedCertificate("both-issuers", &mdbv1.ManagedCertificate{
					Server: &mdbv1.CertificateConfig{IssuerRef: issuer},
					Client: &mdbv1.CertificateConfig{IssuerRef: issuer},
				}),
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "bothUserConfigured", props["managedCertificateIssuers"])
			},
		},
		"managedCertificate on MongoDBMultiCluster": {
			objects: []client.Object{
				&mdbmulti.MongoDBMultiCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "multi-managed-cert", UID: "multi-managed-cert-uid"},
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Security: &mdbv1.Security{
								ManagedCertificate: &mdbv1.ManagedCertificate{
									Client: &mdbv1.CertificateConfig{IssuerRef: issuer},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "clientUserConfigured", props["managedCertificateIssuers"])
			},
		},
		"server duration and renewBefore": {
			objects: []client.Object{
				mdbWithManagedCertificate("server-durations", &mdbv1.ManagedCertificate{
					Server: &mdbv1.CertificateConfig{
						Duration:    &metav1.Duration{Duration: 2160 * time.Hour},
						RenewBefore: &metav1.Duration{Duration: 720 * time.Hour},
					},
				}),
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.Equal(t, "bothOperatorManaged", props["managedCertificateIssuers"])
				assert.EqualValues(t, 7776000, props["managedCertificateServerDurationSeconds"])
				assert.EqualValues(t, 2592000, props["managedCertificateServerRenewBeforeSeconds"])
				assert.NotContains(t, props, "managedCertificateClientDurationSeconds")
				assert.NotContains(t, props, "managedCertificateClientRenewBeforeSeconds")
			},
		},
		"client duration and renewBefore": {
			objects: []client.Object{
				mdbWithManagedCertificate("client-durations", &mdbv1.ManagedCertificate{
					Client: &mdbv1.CertificateConfig{
						Duration:    &metav1.Duration{Duration: 2160 * time.Hour},
						RenewBefore: &metav1.Duration{Duration: 720 * time.Hour},
					},
				}),
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.EqualValues(t, 7776000, props["managedCertificateClientDurationSeconds"])
				assert.EqualValues(t, 2592000, props["managedCertificateClientRenewBeforeSeconds"])
				assert.NotContains(t, props, "managedCertificateServerDurationSeconds")
			},
		},
		"duration without renewBefore leaves renewBefore unset": {
			objects: []client.Object{
				mdbWithManagedCertificate("duration-only", &mdbv1.ManagedCertificate{
					Server: &mdbv1.CertificateConfig{
						Duration: &metav1.Duration{Duration: 2160 * time.Hour},
					},
				}),
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.EqualValues(t, 7776000, props["managedCertificateServerDurationSeconds"])
				assert.NotContains(t, props, "managedCertificateServerRenewBeforeSeconds")
			},
		},
		"zero duration is reported": {
			objects: []client.Object{
				mdbWithManagedCertificate("zero-duration", &mdbv1.ManagedCertificate{
					Server: &mdbv1.CertificateConfig{
						Duration: &metav1.Duration{Duration: 0},
					},
				}),
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.EqualValues(t, 0, props["managedCertificateServerDurationSeconds"])
			},
		},
		"sub-second duration truncates to whole seconds": {
			objects: []client.Object{
				mdbWithManagedCertificate("sub-second-duration", &mdbv1.ManagedCertificate{
					Server: &mdbv1.CertificateConfig{
						Duration: &metav1.Duration{Duration: 1500 * time.Millisecond},
					},
				}),
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.EqualValues(t, 1, props["managedCertificateServerDurationSeconds"])
			},
		},
		"durations on MongoDBMultiCluster": {
			objects: []client.Object{
				&mdbmulti.MongoDBMultiCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "multi-durations", UID: "multi-durations-uid"},
					Spec: mdbmulti.MongoDBMultiSpec{
						DbCommonSpec: mdbv1.DbCommonSpec{
							ResourceType: mdbv1.ReplicaSet,
							Security: &mdbv1.Security{
								ManagedCertificate: &mdbv1.ManagedCertificate{
									Client: &mdbv1.CertificateConfig{
										Duration:    &metav1.Duration{Duration: 2160 * time.Hour},
										RenewBefore: &metav1.Duration{Duration: 720 * time.Hour},
									},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, props map[string]any) {
				t.Helper()
				assert.EqualValues(t, 7776000, props["managedCertificateClientDurationSeconds"])
				assert.EqualValues(t, 2592000, props["managedCertificateClientRenewBeforeSeconds"])
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			k8sClient := mock.NewEmptyFakeClientBuilder().WithObjects(tc.objects...).Build()
			mgr := mockClient.NewManagerWithClient(k8sClient)

			events := collectDeploymentsSnapshot(context.Background(), mgr, testOperatorUUID, testDatabaseStaticImage, testDatabaseNonStaticImage, architectures.NonStatic)

			require.Len(t, events, 1)
			tc.validate(t, events[0].Properties)
		})
	}
}

func TestCollectDeploymentsSnapshotOmManagedCertificate(t *testing.T) {
	issuer := &mdbv1.IssuerRef{Name: "user-issuer"}

	omResource := func(name string, spec omv1.MongoDBOpsManagerSpec) *omv1.MongoDBOpsManager {
		return &omv1.MongoDBOpsManager{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid")},
			Spec:       spec,
		}
	}

	omEvent := func(t *testing.T, events []Event, name string) map[string]any {
		t.Helper()
		event := findEventWithDeploymentUID(events, name+"-uid")
		require.NotNilf(t, event, "event with deploymentUID %s not found", name+"-uid")
		return event.Properties
	}

	tests := map[string]struct {
		objects     []client.Object
		totalEvents int
		validate    func(t *testing.T, events []Event)
	}{
		"nothing set reports nothing": {
			objects: []client.Object{
				omResource("plain-om", omv1.MongoDBOpsManagerSpec{AppDB: &omv1.AppDBSpec{}}),
			},
			totalEvents: 1,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				props := omEvent(t, events, "plain-om")
				assert.NotContains(t, props, "managedCertificateIssuers")
				assert.NotContains(t, props, "backupManagedCertificateIssuers")
				assert.NotContains(t, props, "appDBManagedCertificateIssuers")
			},
		},
		"app server self-signed": {
			objects: []client.Object{
				omResource("om-self-signed", omv1.MongoDBOpsManagerSpec{
					AppDB:    &omv1.AppDBSpec{},
					Security: &omv1.MongoDBOpsManagerSecurity{ManagedCertificate: &omv1.ManagedCertificate{}},
				}),
			},
			totalEvents: 1,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				props := omEvent(t, events, "om-self-signed")
				assert.Equal(t, "bothOperatorManaged", props["managedCertificateIssuers"])
				assert.NotContains(t, props, "managedCertificateServerDurationSeconds")
			},
		},
		"app server user issuer": {
			objects: []client.Object{
				omResource("om-user-issuer", omv1.MongoDBOpsManagerSpec{
					AppDB: &omv1.AppDBSpec{},
					Security: &omv1.MongoDBOpsManagerSecurity{ManagedCertificate: &omv1.ManagedCertificate{
						CertificateConfig: mdbv1.CertificateConfig{IssuerRef: issuer},
					}},
				}),
			},
			totalEvents: 1,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				assert.Equal(t, "serverUserConfigured", omEvent(t, events, "om-user-issuer")["managedCertificateIssuers"])
			},
		},
		"backup self-signed is reported even when backup is disabled": {
			objects: []client.Object{
				omResource("om-backup-self-signed", omv1.MongoDBOpsManagerSpec{
					AppDB: &omv1.AppDBSpec{},
					Backup: &omv1.MongoDBOpsManagerBackup{
						Enabled:            false,
						ManagedCertificate: &omv1.ManagedCertificate{},
					},
				}),
			},
			totalEvents: 1,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				assert.Equal(t, "bothOperatorManaged", omEvent(t, events, "om-backup-self-signed")["backupManagedCertificateIssuers"])
			},
		},
		"backup user issuer": {
			objects: []client.Object{
				omResource("om-backup-user-issuer", omv1.MongoDBOpsManagerSpec{
					AppDB: &omv1.AppDBSpec{},
					Backup: &omv1.MongoDBOpsManagerBackup{
						Enabled: true,
						ManagedCertificate: &omv1.ManagedCertificate{
							CertificateConfig: mdbv1.CertificateConfig{IssuerRef: issuer},
						},
					},
				}),
			},
			totalEvents: 1,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				assert.Equal(t, "serverUserConfigured", omEvent(t, events, "om-backup-user-issuer")["backupManagedCertificateIssuers"])
			},
		},
		"appdb self-signed": {
			objects: []client.Object{
				omResource("om-appdb-self-signed", omv1.MongoDBOpsManagerSpec{
					AppDB: &omv1.AppDBSpec{
						Security: &mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{}},
					},
				}),
			},
			totalEvents: 1,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				assert.Equal(t, "bothOperatorManaged", omEvent(t, events, "om-appdb-self-signed")["appDBManagedCertificateIssuers"])
			},
		},
		"appdb both issuers": {
			objects: []client.Object{
				omResource("om-appdb-both-issuers", omv1.MongoDBOpsManagerSpec{
					AppDB: &omv1.AppDBSpec{
						Security: &mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{
							Server: &mdbv1.CertificateConfig{IssuerRef: issuer},
							Client: &mdbv1.CertificateConfig{IssuerRef: issuer},
						}},
					},
				}),
			},
			totalEvents: 1,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				assert.Equal(t, "bothUserConfigured", omEvent(t, events, "om-appdb-both-issuers")["appDBManagedCertificateIssuers"])
			},
		},
		"external appdb is not reported on the OpsManager event": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					ObjectMeta: metav1.ObjectMeta{Name: "om-external-db", Namespace: "test-ns", UID: "external-db-uid"},
					Spec:       mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{ResourceType: mdbv1.ReplicaSet}},
				},
				omResource("om-external", omv1.MongoDBOpsManagerSpec{
					AppDB: &omv1.AppDBSpec{
						Security: &mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{}},
					},
					ExternalAppDBRef: &omv1.ExternalAppDBRef{Name: "om-external-db", Kind: "MongoDB"},
				}),
			},
			totalEvents: 2,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				assert.NotContains(t, omEvent(t, events, "om-external"), "appDBManagedCertificateIssuers")
			},
		},
		"app server duration and renewBefore": {
			objects: []client.Object{
				omResource("om-durations", omv1.MongoDBOpsManagerSpec{
					AppDB: &omv1.AppDBSpec{},
					Security: &omv1.MongoDBOpsManagerSecurity{ManagedCertificate: &omv1.ManagedCertificate{
						CertificateConfig: mdbv1.CertificateConfig{
							Duration:    &metav1.Duration{Duration: 2160 * time.Hour},
							RenewBefore: &metav1.Duration{Duration: 720 * time.Hour},
						},
					}},
				}),
			},
			totalEvents: 1,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				props := omEvent(t, events, "om-durations")
				assert.EqualValues(t, 7776000, props["managedCertificateServerDurationSeconds"])
				assert.EqualValues(t, 2592000, props["managedCertificateServerRenewBeforeSeconds"])
				assert.NotContains(t, props, "managedCertificateDurationSeconds")
			},
		},
		"backup duration is reported even when backup is disabled": {
			objects: []client.Object{
				omResource("om-backup-durations", omv1.MongoDBOpsManagerSpec{
					AppDB: &omv1.AppDBSpec{},
					Backup: &omv1.MongoDBOpsManagerBackup{
						Enabled: false,
						ManagedCertificate: &omv1.ManagedCertificate{
							CertificateConfig: mdbv1.CertificateConfig{
								Duration:    &metav1.Duration{Duration: 2160 * time.Hour},
								RenewBefore: &metav1.Duration{Duration: 720 * time.Hour},
							},
						},
					},
				}),
			},
			totalEvents: 1,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				props := omEvent(t, events, "om-backup-durations")
				assert.EqualValues(t, 7776000, props["backupManagedCertificateDurationSeconds"])
				assert.EqualValues(t, 2592000, props["backupManagedCertificateRenewBeforeSeconds"])
			},
		},
		"appdb server duration only; client is ignored": {
			objects: []client.Object{
				omResource("om-appdb-durations", omv1.MongoDBOpsManagerSpec{
					AppDB: &omv1.AppDBSpec{
						Security: &mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{
							Server: &mdbv1.CertificateConfig{
								Duration: &metav1.Duration{Duration: 2160 * time.Hour},
							},
							Client: &mdbv1.CertificateConfig{
								Duration:    &metav1.Duration{Duration: 2160 * time.Hour},
								RenewBefore: &metav1.Duration{Duration: 720 * time.Hour},
							},
						}},
					},
				}),
			},
			totalEvents: 1,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				props := omEvent(t, events, "om-appdb-durations")
				assert.EqualValues(t, 7776000, props["appDBManagedCertificateServerDurationSeconds"])
				assert.NotContains(t, props, "appDBManagedCertificateServerRenewBeforeSeconds")
				assert.NotContains(t, props, "appDBManagedCertificateClientDurationSeconds")
				assert.NotContains(t, props, "appDBManagedCertificateClientRenewBeforeSeconds")
			},
		},
		"external appdb durations are not reported": {
			objects: []client.Object{
				&mdbv1.MongoDB{
					ObjectMeta: metav1.ObjectMeta{Name: "om-external-db-2", Namespace: "test-ns", UID: "external-db-2-uid"},
					Spec:       mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{ResourceType: mdbv1.ReplicaSet}},
				},
				omResource("om-external-2", omv1.MongoDBOpsManagerSpec{
					AppDB: &omv1.AppDBSpec{
						Security: &mdbv1.Security{ManagedCertificate: &mdbv1.ManagedCertificate{
							Server: &mdbv1.CertificateConfig{
								Duration: &metav1.Duration{Duration: 2160 * time.Hour},
							},
						}},
					},
					ExternalAppDBRef: &omv1.ExternalAppDBRef{Name: "om-external-db-2", Kind: "MongoDB"},
				}),
			},
			totalEvents: 2,
			validate: func(t *testing.T, events []Event) {
				t.Helper()
				props := omEvent(t, events, "om-external-2")
				assert.NotContains(t, props, "appDBManagedCertificateServerDurationSeconds")
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			k8sClient := mock.NewEmptyFakeClientBuilder().WithObjects(tc.objects...).Build()
			mgr := mockClient.NewManagerWithClient(k8sClient)

			events := collectDeploymentsSnapshot(context.Background(), mgr, testOperatorUUID, testDatabaseStaticImage, testDatabaseNonStaticImage, architectures.NonStatic)

			require.Len(t, events, tc.totalEvents)
			tc.validate(t, events)
		})
	}
}

func mdbWithManagedCertificate(name string, managedCertificate *mdbv1.ManagedCertificate) client.Object {
	var security *mdbv1.Security
	if managedCertificate != nil {
		security = &mdbv1.Security{ManagedCertificate: managedCertificate}
	}

	return &mdbv1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid")},
		Spec: mdbv1.MongoDbSpec{
			DbCommonSpec: mdbv1.DbCommonSpec{
				ResourceType: mdbv1.ReplicaSet,
				Security:     security,
			},
		},
	}
}
