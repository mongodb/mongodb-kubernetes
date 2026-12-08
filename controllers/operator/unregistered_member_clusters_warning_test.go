package operator

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

func TestUnregisteredMemberClustersWarning(t *testing.T) {
	registry := func(names ...string) map[string]multicluster.Entry {
		m := map[string]multicluster.Entry{}
		for _, n := range names {
			m[n] = multicluster.Entry{}
		}
		return m
	}

	tests := []struct {
		name       string
		refs       []clusterSpecListRef
		registered map[string]multicluster.Entry
		want       string
	}{
		{
			name:       "all registered",
			refs:       []clusterSpecListRef{{"spec.clusterSpecList", []string{"c1", "c2"}}},
			registered: registry("c1", "c2", "c3"),
		},
		{
			name:       "no references",
			registered: registry("c1"),
		},
		{
			name:       "some missing",
			refs:       []clusterSpecListRef{{"spec.clusterSpecList", []string{"c1", "c3", "c2"}}},
			registered: registry("c2", "c1"),
			want:       "spec.clusterSpecList contains clusters not registered with the operator: [c3]. Registered member clusters: [c1 c2]. Register the missing clusters with a MemberCluster resource or remove them from the clusterSpecList.",
		},
		{
			name: "multiple paths in input order, missing names in spec order",
			refs: []clusterSpecListRef{
				{"spec.shard.clusterSpecList", []string{"c9", "c1", "c8"}},
				{"spec.configSrv.clusterSpecList", []string{"c1"}},
				{"spec.mongos.clusterSpecList", []string{"c8", "c4"}},
			},
			registered: registry("c2", "c1"),
			want:       "spec.shard.clusterSpecList contains clusters not registered with the operator: [c9 c8], spec.mongos.clusterSpecList contains clusters not registered with the operator: [c8 c4]. Registered member clusters: [c1 c2]. Register the missing clusters with a MemberCluster resource or remove them from the clusterSpecList.",
		},
		{
			name:       "empty registry",
			refs:       []clusterSpecListRef{{"spec.clusterSpecList", []string{"c2", "c1"}}},
			registered: nil,
			want:       "spec.clusterSpecList contains clusters not registered with the operator: [c2 c1]. Registered member clusters: []. Register the missing clusters with a MemberCluster resource or remove them from the clusterSpecList.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			warning, ok := unregisteredMemberClustersWarning(tc.refs, tc.registered)
			assert.Equal(t, tc.want != "", ok)
			assert.Equal(t, tc.want, string(warning))
		})
	}
}
