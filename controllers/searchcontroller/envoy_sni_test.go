package searchcontroller

import (
	"testing"

	"github.com/stretchr/testify/assert"

	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
)

func TestEnvoySNI(t *testing.T) {
	withManagedLB := func(cfg searchv1.ManagedLBConfig) func(*searchv1.MongoDBSearch) {
		return func(s *searchv1.MongoDBSearch) {
			s.Spec.Clusters[0].LoadBalancer = &searchv1.LoadBalancerConfig{Managed: &cfg}
		}
	}

	tests := []struct {
		name           string
		mods           []func(*searchv1.MongoDBSearch)
		wantRS         string
		wantShard      string
		wantClusterLvl string
	}{
		{
			name:           "default proxy service FQDNs",
			wantRS:         "mdb-search-0-proxy-svc.ns.svc.cluster.local",
			wantShard:      "mdb-search-0-shard-0-proxy-svc.ns.svc.cluster.local",
			wantClusterLvl: "mdb-search-0-proxy-svc.ns.svc.cluster.local",
		},
		{
			name:           "externalHostname with shardName placeholder",
			mods:           []func(*searchv1.MongoDBSearch){withManagedLB(searchv1.ManagedLBConfig{ExternalHostname: "{shardName}.lb.example.com:443"})},
			wantRS:         "{shardName}.lb.example.com:443",
			wantShard:      "shard-0.lb.example.com:443",
			wantClusterLvl: "mdb-search-0-proxy-svc.ns.svc.cluster.local",
		},
		{
			name:           "routerHostname",
			mods:           []func(*searchv1.MongoDBSearch){withManagedLB(searchv1.ManagedLBConfig{RouterHostname: "router.lb.example.com:443"})},
			wantRS:         "mdb-search-0-proxy-svc.ns.svc.cluster.local",
			wantShard:      "mdb-search-0-shard-0-proxy-svc.ns.svc.cluster.local",
			wantClusterLvl: "router.lb.example.com:443",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			search := newTestMongoDBSearch("mdb", "ns", tc.mods...)
			assert.Equal(t, tc.wantRS, EnvoyReplicaSetRouteSNI(search, 0, ""))
			assert.Equal(t, tc.wantShard, EnvoyShardRouteSNI(search, 0, "", "shard-0"))
			assert.Equal(t, tc.wantClusterLvl, EnvoyClusterLevelRouteSNI(search, 0, ""))
		})
	}
}
