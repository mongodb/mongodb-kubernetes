package searchcontroller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	mdbcv1 "github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/api/v1" //nolint:depguard
)

func tlsEnterpriseMDB(resourceType mdbv1.ResourceType) *mdbv1.MongoDB {
	mdb := &mdbv1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: "mdb", Namespace: "ns"},
		Spec: mdbv1.MongoDbSpec{
			DbCommonSpec: mdbv1.DbCommonSpec{
				ResourceType: resourceType,
				Security:     &mdbv1.Security{TLSConfig: &mdbv1.TLSConfig{Enabled: true, CA: "my-ca"}},
			},
		},
	}
	return mdb
}

func tlsCommunityMDBC(secret bool) *mdbcv1.MongoDBCommunity {
	tls := mdbcv1.TLS{Enabled: true}
	if secret {
		tls.CaCertificateSecret = &corev1.LocalObjectReference{Name: "ca-secret"}
	} else {
		tls.CaConfigMap = &corev1.LocalObjectReference{Name: "ca-cm"}
	}
	return &mdbcv1.MongoDBCommunity{
		ObjectMeta: metav1.ObjectMeta{Name: "comm", Namespace: "ns"},
		Spec:       mdbcv1.MongoDBCommunitySpec{Security: mdbcv1.Security{TLS: tls}},
	}
}

func TestSourceTLSConfig_CARef(t *testing.T) {
	extSpec := &searchv1.ExternalMongoDBSource{TLS: &searchv1.ExternalMongodTLS{CA: &corev1.LocalObjectReference{Name: "ext-ca"}}}
	communitySecret := tlsCommunityMDBC(true)
	communityCM := tlsCommunityMDBC(false)

	tests := []struct {
		name   string
		source SearchSourceDBResource
		want   SourceCARef
	}{
		{
			"external RS", NewExternalSearchSource("ns", extSpec),
			SourceCARef{Kind: watch.ConfigMap, Name: types.NamespacedName{Namespace: "ns", Name: "ext-ca"}, Key: "ca.crt"},
		},
		{
			"external sharded", NewShardedExternalSearchSource("ns", extSpec),
			SourceCARef{Kind: watch.ConfigMap, Name: types.NamespacedName{Namespace: "ns", Name: "ext-ca"}, Key: "ca.crt"},
		},
		{
			"enterprise RS", NewEnterpriseResourceSearchSource(tlsEnterpriseMDB(mdbv1.ReplicaSet)),
			SourceCARef{Kind: watch.ConfigMap, Name: types.NamespacedName{Namespace: "ns", Name: "my-ca"}, Key: "ca-pem"},
		},
		{
			"internal sharded", NewShardedInternalSearchSource(tlsEnterpriseMDB(mdbv1.ShardedCluster), nil),
			SourceCARef{Kind: watch.ConfigMap, Name: types.NamespacedName{Namespace: "ns", Name: "my-ca"}, Key: "ca-pem"},
		},
		{
			"community secret", NewCommunityResourceSearchSource(communitySecret),
			SourceCARef{Kind: watch.Secret, Name: communitySecret.TLSCaCertificateSecretNamespacedName(), Key: "ca.crt"},
		},
		{
			"community configmap", NewCommunityResourceSearchSource(communityCM),
			SourceCARef{Kind: watch.ConfigMap, Name: communityCM.TLSConfigMapNamespacedName(), Key: "ca.crt"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.source.TLSConfig()
			require.NotNil(t, cfg)
			assert.Equal(t, tc.want, cfg.CARef())
		})
	}
}

func TestSourceClusterDomain(t *testing.T) {
	mdb := tlsEnterpriseMDB(mdbv1.ReplicaSet)
	mdb.Spec.ClusterDomain = "corp.local"
	assert.Equal(t, "corp.local", NewEnterpriseResourceSearchSource(mdb).ClusterDomain())

	sharded := tlsEnterpriseMDB(mdbv1.ShardedCluster)
	sharded.Spec.ClusterDomain = "corp.local"
	assert.Equal(t, "corp.local", NewShardedInternalSearchSource(sharded, nil).ClusterDomain())

	comm := tlsCommunityMDBC(true)
	comm.Spec.ClusterDomain = "corp.local"
	assert.Equal(t, "corp.local", NewCommunityResourceSearchSource(comm).ClusterDomain())

	assert.Equal(t, "cluster.local", NewExternalSearchSource("ns", &searchv1.ExternalMongoDBSource{}).ClusterDomain())
	assert.Equal(t, "cluster.local", NewShardedExternalSearchSource("ns", &searchv1.ExternalMongoDBSource{}).ClusterDomain())
}
