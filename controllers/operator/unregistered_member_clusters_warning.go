package operator

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	mdbstatus "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/status"
	"github.com/mongodb/mongodb-kubernetes/pkg/multicluster"
)

// clusterSpecListRef is a list of cluster names referenced from a single spec field path.
type clusterSpecListRef struct {
	Path         string
	ClusterNames []string
}

// unregisteredMemberClustersWarning returns a warning naming, for each ref in order, the clusters that are not keys of
// registered. All refs are checked, including entries with zero members. Registered cluster names are sorted
// so that the text is stable between reconciles.
func unregisteredMemberClustersWarning(refs []clusterSpecListRef, registered map[string]multicluster.Entry) (mdbstatus.Warning, bool) {
	var parts []string
	for _, ref := range refs {
		var missing []string
		for _, name := range ref.ClusterNames {
			if _, ok := registered[name]; !ok {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			parts = append(parts, fmt.Sprintf("%s contains clusters not registered with the operator: %v", ref.Path, missing))
		}
	}
	if len(parts) == 0 {
		return "", false
	}

	return mdbstatus.Warning(fmt.Sprintf(
		"%s. Registered member clusters: %v. Register the missing clusters with a MemberCluster resource or remove them from the clusterSpecList.",
		strings.Join(parts, ", "),
		slices.Sorted(maps.Keys(registered)),
	)), true
}

func clusterNamesOf(list mdbv1.ClusterSpecList) []string {
	names := make([]string, 0, len(list))
	for _, item := range list {
		names = append(names, item.ClusterName)
	}
	return names
}

// shardedClusterSpecListRefs collects the clusterSpecList references of a multi-cluster sharded cluster spec.
func shardedClusterSpecListRefs(spec *mdbv1.MongoDbSpec) []clusterSpecListRef {
	var refs []clusterSpecListRef
	if spec.ShardSpec != nil {
		refs = append(refs, clusterSpecListRef{"spec.shard.clusterSpecList", clusterNamesOf(spec.ShardSpec.ClusterSpecList)})
	}
	if spec.ConfigSrvSpec != nil {
		refs = append(refs, clusterSpecListRef{"spec.configSrv.clusterSpecList", clusterNamesOf(spec.ConfigSrvSpec.ClusterSpecList)})
	}
	if spec.MongosSpec != nil {
		refs = append(refs, clusterSpecListRef{"spec.mongos.clusterSpecList", clusterNamesOf(spec.MongosSpec.ClusterSpecList)})
	}
	for i, override := range spec.ShardOverrides {
		names := make([]string, 0, len(override.ClusterSpecList))
		for _, item := range override.ClusterSpecList {
			names = append(names, item.ClusterName)
		}
		refs = append(refs, clusterSpecListRef{fmt.Sprintf("spec.shardOverrides[%d].clusterSpecList", i), names})
	}
	return refs
}
