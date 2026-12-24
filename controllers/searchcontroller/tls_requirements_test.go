package searchcontroller

import (
	"crypto/x509"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	mdbcv1 "github.com/mongodb/mongodb-kubernetes/mongodb-community-operator/api/v1" //nolint:depguard
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
)

func nsName(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: "ns", Name: name}
}

func withSearchTLS(s *searchv1.MongoDBSearch) {
	s.Spec.Security.TLS = &searchv1.TLS{}
}

func withExternalSource(spec *searchv1.ExternalMongoDBSource) func(*searchv1.MongoDBSearch) {
	return func(s *searchv1.MongoDBSearch) {
		s.Spec.Source = &searchv1.MongoDBSource{ExternalMongoDBSource: spec}
	}
}

func useExternalTLSSource(helper *MongoDBSearchReconcileHelper) {
	spec := externalRSSourceSpec()
	withExternalSource(spec)(helper.mdbSearch)
	helper.db = NewExternalSearchSource("ns", spec)
}

func newTLSHelper(search *searchv1.MongoDBSearch, source SearchSourceDBResource, objs ...client.Object) *MongoDBSearchReconcileHelper {
	return NewMongoDBSearchReconcileHelper(newTestFakeClient(objs...), search, source, newTestOperatorSearchConfig(), nil, "", nil)
}

func externalRSSourceSpec() *searchv1.ExternalMongoDBSource {
	return &searchv1.ExternalMongoDBSource{
		HostAndPorts: []string{"a.example:27017"},
		TLS:          &searchv1.ExternalMongodTLS{CA: &corev1.LocalObjectReference{Name: "ext-ca"}},
	}
}

func extCARef() SourceCARef {
	return SourceCARef{Kind: watch.ConfigMap, Name: nsName("ext-ca"), Key: "ca.crt"}
}

func tlsEnterpriseMDB(resourceType mdbv1.ResourceType) *mdbv1.MongoDB {
	return &mdbv1.MongoDB{
		ObjectMeta: metav1.ObjectMeta{Name: "mdb", Namespace: "ns"},
		Spec: mdbv1.MongoDbSpec{DbCommonSpec: mdbv1.DbCommonSpec{
			ResourceType: resourceType,
			Security:     &mdbv1.Security{TLSConfig: &mdbv1.TLSConfig{Enabled: true, CA: "my-ca"}},
		}},
	}
}

func tlsCommunityMDBC(caSecret bool) *mdbcv1.MongoDBCommunity {
	tls := mdbcv1.TLS{Enabled: true, CaConfigMap: &corev1.LocalObjectReference{Name: "ca-cm"}}
	if caSecret {
		tls.CaConfigMap, tls.CaCertificateSecret = nil, &corev1.LocalObjectReference{Name: "ca-secret"}
	}
	return &mdbcv1.MongoDBCommunity{ObjectMeta: metav1.ObjectMeta{Name: "comm", Namespace: "ns"}, Spec: mdbcv1.MongoDBCommunitySpec{Security: mdbcv1.Security{TLS: tls}}}
}

func TestSourceTLSConfig(t *testing.T) {
	extSpec := &searchv1.ExternalMongoDBSource{TLS: &searchv1.ExternalMongodTLS{CA: &corev1.LocalObjectReference{Name: "ext-ca"}}}
	corpCommunity := tlsCommunityMDBC(true)
	corpCommunity.Spec.ClusterDomain = "corp.local"
	tests := []struct {
		name   string
		source SearchSourceDBResource
		caRef  SourceCARef
		domain string
	}{
		{"external sharded", NewShardedExternalSearchSource("ns", extSpec), extCARef(), "cluster.local"},
		{"community secret", NewCommunityResourceSearchSource(corpCommunity), SourceCARef{Kind: watch.Secret, Name: nsName("ca-secret"), Key: "ca.crt"}, "corp.local"},
		{"community configmap", NewCommunityResourceSearchSource(tlsCommunityMDBC(false)), SourceCARef{Kind: watch.ConfigMap, Name: nsName("ca-cm"), Key: "ca.crt"}, "cluster.local"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.NotNil(t, tc.source.TLSConfig())
			assert.Equal(t, tc.caRef, tc.source.TLSConfig().CARef)
			assert.Equal(t, tc.domain, tc.source.ClusterDomain())
		})
	}
}

func TestTLSRequirements(t *testing.T) {
	managedLB := func(s *searchv1.MongoDBSearch) {
		s.Spec.Clusters[0].LoadBalancer = &searchv1.LoadBalancerConfig{Managed: &searchv1.ManagedLBConfig{}}
	}
	internal := func(resourceType mdbv1.ResourceType, mods ...func(*searchv1.MongoDBSearch)) func(*testing.T) *MongoDBSearchReconcileHelper {
		return func(*testing.T) *MongoDBSearchReconcileHelper {
			mdb := tlsEnterpriseMDB(resourceType)
			mdb.Spec.ShardCount, mdb.Spec.ClusterDomain = 2, "corp.local"
			search := newTestMongoDBSearch("mdb-search", "ns", append(mods, withSearchTLS)...)
			if resourceType == mdbv1.ShardedCluster {
				return newTLSHelper(search, NewShardedInternalSearchSource(mdb, search))
			}
			return newTLSHelper(search, NewEnterpriseResourceSearchSource(mdb))
		}
	}
	external := func(sourceTLS bool, mods ...func(*searchv1.MongoDBSearch)) func(*testing.T) *MongoDBSearchReconcileHelper {
		return func(*testing.T) *MongoDBSearchReconcileHelper {
			spec := externalRSSourceSpec()
			if !sourceTLS {
				spec.TLS = nil
			}
			return newTLSHelper(newTestMongoDBSearch("mdb-search", "ns", append([]func(*searchv1.MongoDBSearch){withExternalSource(spec)}, mods...)...), NewExternalSearchSource("ns", spec))
		}
	}
	multiCluster := func(clusters []string, mod func(*MongoDBSearchReconcileHelper)) func(*testing.T) *MongoDBSearchReconcileHelper {
		return func(*testing.T) *MongoDBSearchReconcileHelper {
			members := map[string]kubernetesClient.Client{}
			for _, c := range clusters {
				members[c] = newTestFakeClient()
			}
			h := newMCReplicaSetHelper(members, newTestFakeClient())
			withSearchTLS(h.mdbSearch)
			mod(h)
			return h
		}
	}
	shardedMC := func(t *testing.T) *MongoDBSearchReconcileHelper {
		f := newMCShardedFixture(t)
		f.source.tlsConfig = &TLSSourceConfig{CAFileName: "ca.crt", CARef: extCARef()}
		return f.newHelper()
	}
	scramClient := func(s *searchv1.MongoDBSearch) {
		s.Spec.Source.TLS = &searchv1.SourceTLS{ClientCertificateSecret: corev1.LocalObjectReference{Name: "scram-client"}, KeyFilePasswordSecret: corev1.LocalObjectReference{Name: "scram-pw"}}
	}
	x509Client := func(s *searchv1.MongoDBSearch) {
		s.Spec.Source.X509 = &searchv1.X509Auth{ClientCertificateSecret: corev1.LocalObjectReference{Name: "x509-client"}, KeyFilePasswordSecret: corev1.LocalObjectReference{Name: "x509-pw"}}
	}
	oidc := func(idpCA string) func(*searchv1.MongoDBSearch) {
		return func(s *searchv1.MongoDBSearch) {
			s.Spec.Source.OIDC = &searchv1.OIDCAuth{IdPCAConfigMapRef: corev1.LocalObjectReference{Name: idpCA}}
		}
	}
	const (
		mongotRS       = "mongot server mdb-search-search-cert (cluster 0) usage=serverAuth chain=true names=[]"
		extCA          = "source CA ConfigMap ext-ca/ca.crt (cluster 0)"
		enterpriseCA   = "source CA ConfigMap my-ca/ca-pem (cluster 0)"
		corpProxy      = "mdb-search-search-0-proxy-svc.ns.svc.corp.local:27028"
		envoyClientRS0 = "Envoy client mdb-search-search-lb-0-client-cert (cluster 0) usage=clientAuth chain=true names=[]"
	)
	var shardedEnvoy []string
	for i := range 2 {
		for _, shard := range []string{"sh-0", "sh-1", "sh-2"} {
			shardedEnvoy = append(shardedEnvoy, fmt.Sprintf("mongot server certs-mdb-search-search-%d-%s-cert (cluster cluster-%c, shard %s) usage=serverAuth chain=true names=[]", i, shard, 'a'+i, shard))
		}
		shardedEnvoy = append(shardedEnvoy,
			fmt.Sprintf("Envoy server certs-mdb-search-search-lb-%[1]d-cert (cluster cluster-%[2]c) usage=serverAuth chain=false names=[sh-0.mdb-search-search-%[1]d-proxy-svc.ns.svc.cluster.local sh-1.mdb-search-search-%[1]d-proxy-svc.ns.svc.cluster.local sh-2.mdb-search-search-%[1]d-proxy-svc.ns.svc.cluster.local]", i, 'a'+i),
			fmt.Sprintf("Envoy client certs-mdb-search-search-lb-%d-client-cert (cluster cluster-%c) usage=clientAuth chain=true names=[]", i, 'a'+i),
			fmt.Sprintf("source CA ConfigMap ext-ca/ca.crt (cluster cluster-%c)", 'a'+i))
	}

	tests := []struct {
		name  string
		setup func(*testing.T) *MongoDBSearchReconcileHelper
		want  []string
	}{
		{"internal replica set without LB", internal(mdbv1.ReplicaSet), []string{
			"mongot server mdb-search-search-cert (cluster 0) usage=serverAuth chain=true names=[mdb-search-search-0-0.mdb-search-search-0-svc.ns.svc.corp.local:27028]",
			enterpriseCA,
		}},
		{"internal sharded without LB", internal(mdbv1.ShardedCluster), []string{
			"mongot server mdb-search-search-0-mdb-0-cert (cluster 0, shard mdb-0) usage=serverAuth chain=true names=[mdb-search-search-0-mdb-0-0.mdb-search-search-0-mdb-0-svc.ns.svc.corp.local:27028 mdb-search-search-0-mdb-0-proxy-svc.ns.svc.corp.local:27028]",
			"mongot server mdb-search-search-0-mdb-1-cert (cluster 0, shard mdb-1) usage=serverAuth chain=true names=[mdb-search-search-0-mdb-1-0.mdb-search-search-0-mdb-1-svc.ns.svc.corp.local:27028]",
			enterpriseCA,
		}},
		{"internal replica set with managed LB", internal(mdbv1.ReplicaSet, managedLB), []string{
			mongotRS,
			"Envoy server mdb-search-search-lb-0-cert (cluster 0) usage=serverAuth chain=true names=[" + corpProxy + "]",
			envoyClientRS0, enterpriseCA,
		}},
		{"internal sharded with managed LB", internal(mdbv1.ShardedCluster, managedLB), []string{
			"mongot server mdb-search-search-0-mdb-0-cert (cluster 0, shard mdb-0) usage=serverAuth chain=true names=[]",
			"mongot server mdb-search-search-0-mdb-1-cert (cluster 0, shard mdb-1) usage=serverAuth chain=true names=[]",
			"Envoy server mdb-search-search-lb-0-cert (cluster 0) usage=serverAuth chain=true names=[" + corpProxy + " mdb-search-search-0-mdb-0-proxy-svc.ns.svc.corp.local:27028 mdb-search-search-0-mdb-1-proxy-svc.ns.svc.corp.local:27028]",
			envoyClientRS0, enterpriseCA,
		}},
		{"unmanaged LB", internal(mdbv1.ReplicaSet, func(s *searchv1.MongoDBSearch) {
			s.Spec.Clusters[0].LoadBalancer = &searchv1.LoadBalancerConfig{Unmanaged: &searchv1.UnmanagedLBConfig{Endpoint: "lb.example.com:27028"}}
		}), []string{"mongot server mdb-search-search-cert (cluster 0) usage=- chain=false names=[]", enterpriseCA}},
		{"external replica set without LB", external(true, withSearchTLS), []string{"mongot server mdb-search-search-cert (cluster 0) usage=serverAuth chain=false names=[]", extCA}},
		{"external replica set with managed LB per cluster", multiCluster([]string{"cluster-a", "cluster-b"}, func(h *MongoDBSearchReconcileHelper) {
			useExternalTLSSource(h)
			h.mdbSearch.Spec.Clusters[1].LoadBalancer.Managed.ExternalHostname = "lb-b.example.com:443"
		}), []string{
			"mongot server mdb-search-search-cert (cluster cluster-a) usage=serverAuth chain=true names=[]",
			"mongot server mdb-search-search-cert (cluster cluster-b) usage=serverAuth chain=true names=[]",
			"Envoy server mdb-search-search-lb-0-cert (cluster cluster-a) usage=serverAuth chain=false names=[mdb-search-search-0-proxy-svc.ns.svc.cluster.local]",
			"Envoy client mdb-search-search-lb-0-client-cert (cluster cluster-a) usage=clientAuth chain=true names=[]",
			"Envoy server mdb-search-search-lb-1-cert (cluster cluster-b) usage=serverAuth chain=false names=[lb-b.example.com:443]",
			"Envoy client mdb-search-search-lb-1-client-cert (cluster cluster-b) usage=clientAuth chain=true names=[]",
			"source CA ConfigMap ext-ca/ca.crt (cluster cluster-a)",
			"source CA ConfigMap ext-ca/ca.crt (cluster cluster-b)",
		}},
		{"managed LB without source TLS has no Envoy certificates", multiCluster([]string{"cluster-a", "cluster-b"}, func(*MongoDBSearchReconcileHelper) {}), []string{
			"mongot server mdb-search-search-cert (cluster cluster-a) usage=serverAuth chain=true names=[]",
			"mongot server mdb-search-search-cert (cluster cluster-b) usage=serverAuth chain=true names=[]",
		}},
		{"external sharded with managed LB", shardedMC, shardedEnvoy},
		{"skips a cluster without a client", multiCluster([]string{"cluster-b"}, useExternalTLSSource), []string{
			"mongot server mdb-search-search-cert (cluster cluster-b) usage=serverAuth chain=true names=[]",
			"Envoy server mdb-search-search-lb-1-cert (cluster cluster-b) usage=serverAuth chain=false names=[mdb-search-search-1-proxy-svc.ns.svc.cluster.local]",
			"Envoy client mdb-search-search-lb-1-client-cert (cluster cluster-b) usage=clientAuth chain=true names=[]",
			"source CA ConfigMap ext-ca/ca.crt (cluster cluster-b)",
		}},
		{"TLS off", external(false), nil},
		{"scram client certificate under source TLS", external(true, scramClient), []string{"mongot client scram-client (cluster 0) usage=clientAuth chain=false names=[] password=scram-pw", extCA}},
		{"scram client certificate with source TLS off", external(false, scramClient), nil},
		{"x509 client certificate", external(true, x509Client), []string{"mongot x509 client x509-client (cluster 0) usage=clientAuth chain=false names=[] password=x509-pw", extCA}},
		{"OIDC IdP CA", external(true, oidc("idp-ca")), []string{extCA, "OIDC identity-provider CA ConfigMap idp-ca/" + OIDCIdPCAConfigMapKey + " (cluster 0)"}},
		{"OIDC without IdP CA", external(true, oidc("")), []string{extCA}},
	}
	usage := map[x509.ExtKeyUsage]string{x509.ExtKeyUsageAny: "-", x509.ExtKeyUsageServerAuth: "serverAuth", x509.ExtKeyUsageClientAuth: "clientAuth"}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.setup(t)
			plan, err := h.buildReconcilePlan(zap.S())
			require.NoError(t, err)
			certs, cas := h.tlsRequirements(plan)

			cluster := func(c clusterRef) string {
				want := h.client
				if c.Name != "" {
					want = h.memberClients[c.Name]
				}
				assert.True(t, want == c.Client, "requirement on %s uses another cluster's client", c.label())
				return c.label()
			}
			var got []string
			for _, c := range certs {
				location := cluster(c.Cluster)
				if c.ShardName != "" {
					location += ", shard " + c.ShardName
				}
				line := fmt.Sprintf("%s %s (%s) usage=%s chain=%t names=%v", c.Role, c.Secret.Name, location, usage[c.Usage], c.VerifyChain, c.Names)
				if c.PasswordSecret.Name != "" {
					line += " password=" + c.PasswordSecret.Name
				}
				got = append(got, line)
				assert.Equal(t, "ns", c.Secret.Namespace)
			}
			for _, c := range cas {
				got = append(got, fmt.Sprintf("%s %s %s/%s (%s)", c.Role, c.Ref.Kind, c.Ref.Name.Name, c.Ref.Key, cluster(c.Cluster)))
			}
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}
