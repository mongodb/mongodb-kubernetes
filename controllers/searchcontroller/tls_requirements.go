package searchcontroller

import (
	"crypto/x509"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
)

type certRole string

const (
	roleMongotServer     certRole = "mongot server"
	roleMongotClient     certRole = "mongot client"
	roleMongotX509Client certRole = "mongot x509 client"
	roleEnvoyServer      certRole = "Envoy server"
	roleEnvoyClient      certRole = "Envoy client"
)

type caRole string

const (
	caRoleSource caRole = "source CA"
	caRoleOIDC   caRole = "OIDC identity-provider CA"
)

type clusterRef struct {
	Name   string
	Index  int
	Client kubernetesClient.Client
}

func (c clusterRef) label() string {
	if c.Name == "" {
		return fmt.Sprintf("cluster %d", c.Index)
	}
	return "cluster " + c.Name
}

// certRequirement lists only what the verifier is known to enforce; ExtKeyUsageAny skips the usage.
type certRequirement struct {
	Role           certRole
	Secret         types.NamespacedName
	Cluster        clusterRef
	ShardName      string
	PasswordSecret types.NamespacedName
	Usage          x509.ExtKeyUsage
	VerifyChain    bool
	Names          []string
}

type caRequirement struct {
	Role    caRole
	Ref     SourceCARef
	Cluster clusterRef
}

func (r *MongoDBSearchReconcileHelper) tlsRequirements(plan reconcilePlan) ([]certRequirement, []caRequirement) {
	search := r.mdbSearch
	sourceTLS := r.db.TLSConfig()
	internal := !search.IsExternalMongoDBSource()
	managedLB := search.IsLBModeManaged()
	noLB := !managedLB && !search.IsLBModeUnmanaged()
	clusterDomain := r.db.ClusterDomain()
	var shardNames []string
	shardedSource, sharded := r.db.(SearchSourceShardedDeployment)
	if sharded {
		shardNames = shardedSource.GetShardNames()
	}

	var certs []certRequirement
	var clusters []clusterRef
	for _, u := range plan.units {
		if u.client == nil {
			continue
		}
		cluster := clusterRef{Name: u.clusterName, Index: u.clusterIndex, Client: u.client}
		if !slices.ContainsFunc(clusters, func(c clusterRef) bool { return c.Index == u.clusterIndex }) {
			clusters = append(clusters, cluster)
		}
		if search.IsTLSConfigured() {
			// Without an LB mongod verifies mongot directly; a managed LB verifies it with the source CA.
			// An unmanaged LB may terminate TLS with a policy the operator can't see.
			req := certRequirement{
				Role:           roleMongotServer,
				Secret:         u.tlsResource.TLSSecretNamespacedName(),
				Cluster:        cluster,
				ShardName:      u.shardName,
				PasswordSecret: search.GrpcKeyFilePasswordSecret(),
				VerifyChain:    managedLB || (internal && noLB),
			}
			// mongod and Envoy both verify mongot with the TLS server purpose.
			if !search.IsLBModeUnmanaged() {
				req.Usage = x509.ExtKeyUsageServerAuth
			}
			// Behind an LB the client dials the LB, and an external source's mongotHost is customer-set.
			if internal && noLB && u.shardName == "" {
				req.Names = []string{mongotHostAndPort(search, clusterDomain, u.clusterIndex)}
			} else if internal && noLB {
				req.Names = []string{mongotEndpointForShard(search, u.shardName, clusterDomain, u.clusterIndex)}
				// mongos dials the first shard's proxy Service; see GetMongosConfigParametersForSharded.
				if slices.Index(shardNames, u.shardName) == 0 {
					req.Names = append(req.Names, proxyServiceHostAndPortForShard(search, u.clusterIndex, u.shardName, clusterDomain))
				}
			}
			certs = append(certs, req)
		}
	}

	var cas []caRequirement
	for _, cluster := range clusters {
		if search.HasScramClientCert() && sourceTLS != nil {
			certs = append(certs, certRequirement{Role: roleMongotClient, Secret: search.ScramClientCertSecret(), Cluster: cluster, PasswordSecret: search.ScramKeyFilePasswordSecret(), Usage: x509.ExtKeyUsageClientAuth, VerifyChain: internal})
		}
		if search.IsX509Auth() {
			certs = append(certs, certRequirement{Role: roleMongotX509Client, Secret: search.X509ClientCertSecret(), Cluster: cluster, PasswordSecret: search.X509KeyFilePasswordSecret(), Usage: x509.ExtKeyUsageClientAuth, VerifyChain: internal})
		}
		if sourceTLS != nil {
			cas = append(cas, caRequirement{Role: caRoleSource, Ref: sourceTLS.CARef, Cluster: cluster})
		}
		if search.IsOIDCAuth() && search.Spec.Source.OIDC.IdPCAConfigMapRef.Name != "" {
			ref := SourceCARef{Kind: watch.ConfigMap, Name: types.NamespacedName{Namespace: search.Namespace, Name: search.Spec.Source.OIDC.IdPCAConfigMapRef.Name}, Key: OIDCIdPCAConfigMapKey}
			cas = append(cas, caRequirement{Role: caRoleOIDC, Ref: ref, Cluster: cluster})
		}
		// Envoy mounts the LB certificates only when the source uses TLS.
		if search.IsTLSConfigured() && managedLB && sourceTLS != nil {
			// The server cert must cover what mongod/mongos dial: an internal source's mongotHost, or an
			// external source's route SNIs. mongos may dial a shard route, so the router route is left out.
			var names []string
			switch {
			case internal && !sharded:
				names = []string{mongotHostAndPort(search, clusterDomain, cluster.Index)}
			case !sharded:
				names = []string{EnvoyReplicaSetRouteSNI(search, cluster.Index, cluster.Name)}
			case internal:
				// The sharded cluster controller writes mongos's mongotHost with clusterName "".
				names = []string{mongotEndpointForClusterLevel(search, cluster.Index, "", clusterDomain)}
			}
			for _, shard := range shardNames {
				if internal {
					names = append(names, mongotEndpointForShard(search, shard, clusterDomain, cluster.Index))
				} else {
					names = append(names, EnvoyShardRouteSNI(search, cluster.Index, cluster.Name, shard))
				}
			}
			certs = append(certs,
				certRequirement{Role: roleEnvoyServer, Secret: search.LoadBalancerServerCert(cluster.Index), Cluster: cluster, Usage: x509.ExtKeyUsageServerAuth, VerifyChain: internal, Names: names},
				// mongot verifies Envoy's client certificate: its gRPC server runs mTLS when the source uses TLS.
				certRequirement{Role: roleEnvoyClient, Secret: search.LoadBalancerClientCert(cluster.Index), Cluster: cluster, Usage: x509.ExtKeyUsageClientAuth, VerifyChain: true},
			)
		}
	}
	return certs, cas
}
