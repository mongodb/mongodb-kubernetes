package searchcontroller

import (
	"crypto/x509"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/types"

	corev1 "k8s.io/api/core/v1"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
)

func nsName(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: "ns", Name: name}
}

func withSearchTLS(s *searchv1.MongoDBSearch) {
	s.Spec.Security.TLS = &searchv1.TLS{}
}

func tlsRequirementsFor(t *testing.T, helper *MongoDBSearchReconcileHelper) ([]certRequirement, []caRequirement) {
	t.Helper()
	plan, err := helper.buildReconcilePlan(zap.S())
	require.NoError(t, err)
	return helper.tlsRequirements(plan)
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

func mongotServerReq(secret string, cluster clusterRef, shard string, usageCertain, chainCertain bool, names ...requiredName) certRequirement {
	return certRequirement{
		Role:              roleMongotServer,
		Secret:            nsName(secret),
		Cluster:           cluster,
		ShardName:         shard,
		AllowEncryptedKey: true,
		Usage:             x509.ExtKeyUsageServerAuth,
		UsageCertain:      usageCertain,
		ChainCertain:      chainCertain,
		Names:             names,
	}
}

func TestTLSRequirements_InternalRSNoLB(t *testing.T) {
	mdb := tlsEnterpriseMDB(mdbv1.ReplicaSet)
	mdb.Spec.ClusterDomain = "corp.local"
	search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS)
	c := newTestFakeClient()
	helper := NewMongoDBSearchReconcileHelper(c, search, NewEnterpriseResourceSearchSource(mdb), newTestOperatorSearchConfig(), nil, "", nil)

	certs, cas := tlsRequirementsFor(t, helper)

	cluster := clusterRef{Index: 0, Client: c}
	assert.Equal(t, []certRequirement{
		mongotServerReq("mdb-search-search-cert", cluster, "", true, true,
			requiredName{Host: "mdb-search-search-0-0.mdb-search-search-0-svc.ns.svc.corp.local", Certain: true}),
	}, certs)
	assert.Equal(t, []caRequirement{
		{Role: caRoleSource, Ref: SourceCARef{Kind: watch.ConfigMap, Name: nsName("my-ca"), Key: "ca-pem"}, Cluster: cluster, ReportMissing: true},
	}, cas)
}

func TestTLSRequirements_InternalShardedNoLB(t *testing.T) {
	mdb := tlsEnterpriseMDB(mdbv1.ShardedCluster)
	mdb.Spec.ShardCount = 2
	mdb.Spec.ClusterDomain = "corp.local"
	search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS)
	c := newTestFakeClient()
	helper := NewMongoDBSearchReconcileHelper(c, search, NewShardedInternalSearchSource(mdb, search), newTestOperatorSearchConfig(), nil, "", nil)

	certs, _ := tlsRequirementsFor(t, helper)

	cluster := clusterRef{Index: 0, Client: c}
	assert.Equal(t, []certRequirement{
		mongotServerReq("mdb-search-search-0-mdb-0-cert", cluster, "mdb-0", true, true,
			requiredName{Host: "mdb-search-search-0-mdb-0-0.mdb-search-search-0-mdb-0-svc.ns.svc.corp.local", Certain: true},
			requiredName{Host: "mdb-search-search-0-mdb-0-proxy-svc.ns.svc.corp.local", Certain: true}),
		mongotServerReq("mdb-search-search-0-mdb-1-cert", cluster, "mdb-1", true, true,
			requiredName{Host: "mdb-search-search-0-mdb-1-0.mdb-search-search-0-mdb-1-svc.ns.svc.corp.local", Certain: true}),
	}, certs)
}

func TestTLSRequirements_ManagedLBMongotNamesUncertain(t *testing.T) {
	t.Run("replica set", func(t *testing.T) {
		a := newTestFakeClient()
		b := newTestFakeClient()
		helper := newMCReplicaSetHelper(map[string]kubernetesClient.Client{"cluster-a": a, "cluster-b": b}, newTestFakeClient())
		withSearchTLS(helper.mdbSearch)

		certs, _ := tlsRequirementsFor(t, helper)

		clusterA := clusterRef{Name: "cluster-a", Index: 0, Client: a}
		clusterB := clusterRef{Name: "cluster-b", Index: 1, Client: b}
		assert.Equal(t, []certRequirement{
			envoyClientReq("mdb-search-search-lb-0-client-cert", clusterA),
			envoyClientReq("mdb-search-search-lb-1-client-cert", clusterB),
			envoyServerReq("mdb-search-search-lb-0-cert", clusterA, false,
				requiredName{Host: "mdb-search-search-0-proxy-svc.ns.svc.cluster.local", Certain: true}),
			envoyServerReq("mdb-search-search-lb-1-cert", clusterB, false,
				requiredName{Host: "mdb-search-search-1-proxy-svc.ns.svc.cluster.local", Certain: true}),
			mongotServerReq("mdb-search-search-cert", clusterA, "", false, true,
				requiredName{Host: "mdb-search-search-0-proxy-svc.ns.svc.cluster.local"}),
			mongotServerReq("mdb-search-search-cert", clusterB, "", false, true,
				requiredName{Host: "mdb-search-search-1-proxy-svc.ns.svc.cluster.local"}),
		}, certs)
	})

	t.Run("sharded", func(t *testing.T) {
		f := newMCShardedFixture(t)

		certs, cas := tlsRequirementsFor(t, f.newHelper())

		var clients, servers, mongots []certRequirement
		for _, cl := range []clusterRef{
			{Name: "cluster-a", Index: 0, Client: f.members["cluster-a"]},
			{Name: "cluster-b", Index: 1, Client: f.members["cluster-b"]},
		} {
			clients = append(clients, envoyClientReq(fmt.Sprintf("certs-mdb-search-search-lb-%d-client-cert", cl.Index), cl))
			var envoyNames []requiredName
			for _, shard := range []string{"sh-0", "sh-1", "sh-2"} {
				envoyNames = append(envoyNames, requiredName{Host: fmt.Sprintf("%s.mdb-search-search-%d-proxy-svc.ns.svc.cluster.local", shard, cl.Index), Certain: true})
				mongots = append(mongots, mongotServerReq(fmt.Sprintf("certs-mdb-search-search-%d-%s-cert", cl.Index, shard), cl, shard, false, true,
					requiredName{Host: fmt.Sprintf("mdb-search-search-%d-%s-proxy-svc.ns.svc.cluster.local", cl.Index, shard)}))
			}
			envoyNames = append(envoyNames, requiredName{Host: fmt.Sprintf("mdb-search-search-%d-proxy-svc.ns.svc.cluster.local", cl.Index)})
			servers = append(servers, envoyServerReq(fmt.Sprintf("certs-mdb-search-search-lb-%d-cert", cl.Index), cl, false, envoyNames...))
		}
		assert.Equal(t, slices.Concat(clients, servers, mongots), certs)
		assert.Empty(t, cas)
	})
}

func TestTLSRequirements_ExternalNoLBNoNames(t *testing.T) {
	spec := externalRSSourceSpec()
	search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS, func(s *searchv1.MongoDBSearch) {
		s.Spec.Source = &searchv1.MongoDBSource{ExternalMongoDBSource: spec}
	})
	c := newTestFakeClient()
	helper := NewMongoDBSearchReconcileHelper(c, search, NewExternalSearchSource("ns", spec), newTestOperatorSearchConfig(), nil, "", nil)

	certs, cas := tlsRequirementsFor(t, helper)

	cluster := clusterRef{Index: 0, Client: c}
	assert.Equal(t, []certRequirement{mongotServerReq("mdb-search-search-cert", cluster, "", true, false)}, certs)
	assert.Equal(t, []caRequirement{{Role: caRoleSource, Ref: extCARef(), Cluster: cluster, ReportMissing: true}}, cas)
}

func TestTLSRequirements_UnmanagedEndpointWithPort(t *testing.T) {
	mdb := tlsEnterpriseMDB(mdbv1.ReplicaSet)
	search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS, func(s *searchv1.MongoDBSearch) {
		s.Spec.Clusters[0].LoadBalancer = &searchv1.LoadBalancerConfig{Unmanaged: &searchv1.UnmanagedLBConfig{Endpoint: "lb.example.com:27028"}}
	})
	c := newTestFakeClient()
	helper := NewMongoDBSearchReconcileHelper(c, search, NewEnterpriseResourceSearchSource(mdb), newTestOperatorSearchConfig(), nil, "", nil)

	certs, _ := tlsRequirementsFor(t, helper)

	assert.Equal(t, []certRequirement{
		mongotServerReq("mdb-search-search-cert", clusterRef{Index: 0, Client: c}, "", false, false,
			requiredName{Host: "lb.example.com"}),
	}, certs)
}

func TestTLSRequirements_ClientCerts(t *testing.T) {
	scramClient := func(s *searchv1.MongoDBSearch) {
		s.Spec.Source.TLS = &searchv1.SourceTLS{
			ClientCertificateSecret: corev1.LocalObjectReference{Name: "scram-client"},
			KeyFilePasswordSecret:   corev1.LocalObjectReference{Name: "scram-pw"},
		}
	}
	x509Client := func(s *searchv1.MongoDBSearch) {
		s.Spec.Source.X509 = &searchv1.X509Auth{
			ClientCertificateSecret: corev1.LocalObjectReference{Name: "x509-client"},
			KeyFilePasswordSecret:   corev1.LocalObjectReference{Name: "x509-pw"},
		}
	}
	clientReq := func(role certRole, secret, password string, cluster clusterRef) certRequirement {
		return certRequirement{
			Role:              role,
			Secret:            nsName(secret),
			Cluster:           cluster,
			PasswordSecret:    nsName(password),
			AllowEncryptedKey: true,
			Usage:             x509.ExtKeyUsageClientAuth,
			UsageCertain:      true,
		}
	}

	tests := []struct {
		name      string
		sourceTLS bool
		mod       func(*searchv1.MongoDBSearch)
		want      func(clusterRef) []certRequirement
	}{
		{"scram client cert under source TLS", true, scramClient, func(c clusterRef) []certRequirement {
			return []certRequirement{clientReq(roleMongotClient, "scram-client", "scram-pw", c)}
		}},
		{"scram client cert with source TLS off", false, scramClient, func(clusterRef) []certRequirement { return nil }},
		{"x509 client cert", true, x509Client, func(c clusterRef) []certRequirement {
			return []certRequirement{clientReq(roleMongotX509Client, "x509-client", "x509-pw", c)}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := externalRSSourceSpec()
			if !tc.sourceTLS {
				spec.TLS = nil
			}
			search := newTestMongoDBSearch("mdb-search", "ns", func(s *searchv1.MongoDBSearch) {
				s.Spec.Source = &searchv1.MongoDBSource{ExternalMongoDBSource: spec}
			}, tc.mod)
			c := newTestFakeClient()
			helper := NewMongoDBSearchReconcileHelper(c, search, NewExternalSearchSource("ns", spec), newTestOperatorSearchConfig(), nil, "", nil)

			certs, _ := tlsRequirementsFor(t, helper)

			assert.Equal(t, tc.want(clusterRef{Index: 0, Client: c}), certs)
		})
	}
}

func TestTLSRequirements_CAs(t *testing.T) {
	tests := []struct {
		name  string
		oidc  *searchv1.OIDCAuth
		wantA func(a, b clusterRef) []caRequirement
	}{
		{"source CA per cluster", nil, func(a, b clusterRef) []caRequirement {
			return []caRequirement{
				{Role: caRoleSource, Ref: extCARef(), Cluster: a, ReportMissing: true},
				{Role: caRoleSource, Ref: extCARef(), Cluster: b, ReportMissing: true},
			}
		}},
		{"OIDC IdP CA per cluster", &searchv1.OIDCAuth{IdPCAConfigMapRef: corev1.LocalObjectReference{Name: "idp-ca"}}, func(a, b clusterRef) []caRequirement {
			idp := SourceCARef{Kind: watch.ConfigMap, Name: nsName("idp-ca"), Key: OIDCIdPCAConfigMapKey}
			return []caRequirement{
				{Role: caRoleOIDC, Ref: idp, Cluster: a},
				{Role: caRoleOIDC, Ref: idp, Cluster: b},
				{Role: caRoleSource, Ref: extCARef(), Cluster: a, ReportMissing: true},
				{Role: caRoleSource, Ref: extCARef(), Cluster: b, ReportMissing: true},
			}
		}},
		{"OIDC without IdP CA", &searchv1.OIDCAuth{}, func(a, b clusterRef) []caRequirement {
			return []caRequirement{
				{Role: caRoleSource, Ref: extCARef(), Cluster: a, ReportMissing: true},
				{Role: caRoleSource, Ref: extCARef(), Cluster: b, ReportMissing: true},
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestFakeClient()
			b := newTestFakeClient()
			helper := newMCReplicaSetHelper(map[string]kubernetesClient.Client{"cluster-a": a, "cluster-b": b}, newTestFakeClient())
			spec := externalRSSourceSpec()
			helper.mdbSearch.Spec.Source = &searchv1.MongoDBSource{ExternalMongoDBSource: spec, OIDC: tc.oidc}
			helper.db = NewExternalSearchSource("ns", spec)

			_, cas := tlsRequirementsFor(t, helper)

			assert.Equal(t, tc.wantA(
				clusterRef{Name: "cluster-a", Index: 0, Client: a},
				clusterRef{Name: "cluster-b", Index: 1, Client: b},
			), cas)
		})
	}
}

func TestTLSRequirements_SkipsNilClient(t *testing.T) {
	b := newTestFakeClient()
	helper := newMCReplicaSetHelper(map[string]kubernetesClient.Client{"cluster-b": b}, newTestFakeClient())
	withSearchTLS(helper.mdbSearch)
	spec := externalRSSourceSpec()
	helper.mdbSearch.Spec.Source.ExternalMongoDBSource = spec
	helper.db = NewExternalSearchSource("ns", spec)

	certs, cas := tlsRequirementsFor(t, helper)

	cluster := clusterRef{Name: "cluster-b", Index: 1, Client: b}
	assert.Equal(t, []certRequirement{
		envoyClientReq("mdb-search-search-lb-1-client-cert", cluster),
		envoyServerReq("mdb-search-search-lb-1-cert", cluster, false,
			requiredName{Host: "mdb-search-search-1-proxy-svc.ns.svc.cluster.local", Certain: true}),
		mongotServerReq("mdb-search-search-cert", cluster, "", false, true,
			requiredName{Host: "mdb-search-search-1-proxy-svc.ns.svc.cluster.local"}),
	}, certs)
	assert.Equal(t, []caRequirement{{Role: caRoleSource, Ref: extCARef(), Cluster: cluster, ReportMissing: true}}, cas)
}

func TestTLSRequirements_TLSOffEmitsNoL1(t *testing.T) {
	helper := newMCReplicaSetHelper(map[string]kubernetesClient.Client{"cluster-a": newTestFakeClient(), "cluster-b": newTestFakeClient()}, newTestFakeClient())

	certs, cas := tlsRequirementsFor(t, helper)

	assert.Empty(t, certs)
	assert.Empty(t, cas)
}

func TestClusterRefLabel(t *testing.T) {
	assert.Equal(t, "cluster cluster-a", clusterRef{Name: "cluster-a", Index: 3}.label())
	assert.Equal(t, "cluster 2", clusterRef{Index: 2}.label())
}

func requirementsWithRoles(certs []certRequirement, roles ...certRole) []certRequirement {
	var out []certRequirement
	for _, c := range certs {
		if slices.Contains(roles, c.Role) {
			out = append(out, c)
		}
	}
	return out
}

func envoyServerReq(secret string, cluster clusterRef, chainCertain bool, names ...requiredName) certRequirement {
	return certRequirement{
		Role:          roleEnvoyServer,
		Secret:        nsName(secret),
		Cluster:       cluster,
		ReportMissing: true,
		Usage:         x509.ExtKeyUsageServerAuth,
		UsageCertain:  true,
		ChainCertain:  chainCertain,
		Names:         names,
	}
}

func envoyClientReq(secret string, cluster clusterRef) certRequirement {
	return certRequirement{
		Role:          roleEnvoyClient,
		Secret:        nsName(secret),
		Cluster:       cluster,
		ReportMissing: true,
		Usage:         x509.ExtKeyUsageClientAuth,
		ChainCertain:  true,
	}
}

func TestTLSRequirements_EnvoyRows(t *testing.T) {
	managedLB := func(s *searchv1.MongoDBSearch) {
		s.Spec.Clusters[0].LoadBalancer = &searchv1.LoadBalancerConfig{Managed: &searchv1.ManagedLBConfig{}}
	}

	t.Run("internal replica set", func(t *testing.T) {
		mdb := tlsEnterpriseMDB(mdbv1.ReplicaSet)
		mdb.Spec.ClusterDomain = "corp.local"
		search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS, managedLB)
		c := newTestFakeClient()
		helper := NewMongoDBSearchReconcileHelper(c, search, NewEnterpriseResourceSearchSource(mdb), newTestOperatorSearchConfig(), nil, "", nil)

		certs, _ := tlsRequirementsFor(t, helper)

		cluster := clusterRef{Index: 0, Client: c}
		assert.Equal(t, []certRequirement{
			envoyClientReq("mdb-search-search-lb-0-client-cert", cluster),
			envoyServerReq("mdb-search-search-lb-0-cert", cluster, true,
				requiredName{Host: "mdb-search-search-0-proxy-svc.ns.svc.corp.local", Certain: true}),
		}, requirementsWithRoles(certs, roleEnvoyClient, roleEnvoyServer))
	})

	t.Run("internal sharded", func(t *testing.T) {
		mdb := tlsEnterpriseMDB(mdbv1.ShardedCluster)
		mdb.Spec.ShardCount = 2
		mdb.Spec.ClusterDomain = "corp.local"
		search := newTestMongoDBSearch("mdb-search", "ns", withSearchTLS, managedLB)
		c := newTestFakeClient()
		helper := NewMongoDBSearchReconcileHelper(c, search, NewShardedInternalSearchSource(mdb, search), newTestOperatorSearchConfig(), nil, "", nil)

		certs, _ := tlsRequirementsFor(t, helper)

		cluster := clusterRef{Index: 0, Client: c}
		assert.Equal(t, []certRequirement{
			envoyClientReq("mdb-search-search-lb-0-client-cert", cluster),
			envoyServerReq("mdb-search-search-lb-0-cert", cluster, true,
				requiredName{Host: "mdb-search-search-0-mdb-0-proxy-svc.ns.svc.corp.local", Certain: true},
				requiredName{Host: "mdb-search-search-0-mdb-1-proxy-svc.ns.svc.corp.local", Certain: true},
				requiredName{Host: "mdb-search-search-0-proxy-svc.ns.svc.corp.local", Certain: true}),
		}, requirementsWithRoles(certs, roleEnvoyClient, roleEnvoyServer))
	})

	t.Run("external replica set", func(t *testing.T) {
		a := newTestFakeClient()
		b := newTestFakeClient()
		helper := newMCReplicaSetHelper(map[string]kubernetesClient.Client{"cluster-a": a, "cluster-b": b}, newTestFakeClient())
		withSearchTLS(helper.mdbSearch)
		helper.mdbSearch.Spec.Clusters[1].LoadBalancer.Managed.ExternalHostname = "lb-b.example.com:443"

		certs, _ := tlsRequirementsFor(t, helper)

		clusterA := clusterRef{Name: "cluster-a", Index: 0, Client: a}
		clusterB := clusterRef{Name: "cluster-b", Index: 1, Client: b}
		assert.Equal(t, []certRequirement{
			envoyClientReq("mdb-search-search-lb-0-client-cert", clusterA),
			envoyClientReq("mdb-search-search-lb-1-client-cert", clusterB),
			envoyServerReq("mdb-search-search-lb-0-cert", clusterA, false,
				requiredName{Host: "mdb-search-search-0-proxy-svc.ns.svc.cluster.local", Certain: true}),
			envoyServerReq("mdb-search-search-lb-1-cert", clusterB, false,
				requiredName{Host: "lb-b.example.com", Certain: true}),
		}, requirementsWithRoles(certs, roleEnvoyClient, roleEnvoyServer))
	})

	t.Run("external sharded", func(t *testing.T) {
		f := newMCShardedFixture(t)

		certs, _ := tlsRequirementsFor(t, f.newHelper())

		var clients, servers []certRequirement
		for _, cl := range []clusterRef{
			{Name: "cluster-a", Index: 0, Client: f.members["cluster-a"]},
			{Name: "cluster-b", Index: 1, Client: f.members["cluster-b"]},
		} {
			clients = append(clients, envoyClientReq(fmt.Sprintf("certs-mdb-search-search-lb-%d-client-cert", cl.Index), cl))
			var names []requiredName
			for _, shard := range []string{"sh-0", "sh-1", "sh-2"} {
				names = append(names, requiredName{Host: fmt.Sprintf("%s.mdb-search-search-%d-proxy-svc.ns.svc.cluster.local", shard, cl.Index), Certain: true})
			}
			names = append(names, requiredName{Host: fmt.Sprintf("mdb-search-search-%d-proxy-svc.ns.svc.cluster.local", cl.Index)})
			servers = append(servers, envoyServerReq(fmt.Sprintf("certs-mdb-search-search-lb-%d-cert", cl.Index), cl, false, names...))
		}
		assert.Equal(t, append(clients, servers...), requirementsWithRoles(certs, roleEnvoyClient, roleEnvoyServer))
	})
}
