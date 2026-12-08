package searchcontroller

import (
	"fmt"

	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
)

// EnvoyReplicaSetRouteSNI returns the SNI hostname the Envoy replica-set route matches.
func EnvoyReplicaSetRouteSNI(search *searchv1.MongoDBSearch, clusterIndex int, clusterName string) string {
	if endpoint := search.GetManagedLBEndpointForCluster(clusterName); endpoint != "" {
		return endpoint
	}
	return envoyProxyServiceFQDN(search.ProxyServiceNamespacedNameForCluster(clusterIndex).Name, search.Namespace)
}

// EnvoyShardRouteSNI returns the SNI hostname the Envoy per-shard route matches.
func EnvoyShardRouteSNI(search *searchv1.MongoDBSearch, clusterIndex int, clusterName, shardName string) string {
	if endpoint := search.GetManagedLBEndpointForClusterShard(clusterName, shardName); endpoint != "" {
		return endpoint
	}
	return envoyProxyServiceFQDN(search.ProxyServiceNameForClusterShard(clusterIndex, shardName).Name, search.Namespace)
}

// EnvoyClusterLevelRouteSNI returns the SNI hostname the Envoy cluster-level (mongos) route matches.
func EnvoyClusterLevelRouteSNI(search *searchv1.MongoDBSearch, clusterIndex int, clusterName string) string {
	if endpoint := search.GetRouterHostnameForCluster(clusterName); endpoint != "" {
		return endpoint
	}
	return envoyProxyServiceFQDN(search.ProxyServiceNamespacedNameForCluster(clusterIndex).Name, search.Namespace)
}

func envoyProxyServiceFQDN(serviceName, namespace string) string {
	return fmt.Sprintf("%s.%s.svc.cluster.local", serviceName, namespace)
}
