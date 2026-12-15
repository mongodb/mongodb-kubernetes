package searchcontroller

import (
	"cmp"
	"crypto/x509"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/types"

	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/tls"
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

// clusterRef is the member cluster a requirement is checked on, with that cluster's client.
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

// requiredName is a hostname a server cert must cover. Certain is false when the
// client may dial a different name, so a mismatch is only logged.
type requiredName struct {
	Host    string
	Certain bool
}

// certRequirement is one cert Secret to check on one cluster. The *Certain flags say
// whether the operator knows the verifier enforces that property.
type certRequirement struct {
	Role              certRole
	Secret            types.NamespacedName
	Cluster           clusterRef
	ShardName         string
	PasswordSecret    types.NamespacedName
	AllowEncryptedKey bool
	ReportMissing     bool
	Usage             x509.ExtKeyUsage
	UsageCertain      bool
	ChainCertain      bool
	Names             []requiredName
}

// caRequirement is one CA bundle to check on one cluster.
type caRequirement struct {
	Role          caRole
	Ref           SourceCARef
	Cluster       clusterRef
	ReportMissing bool
}

// tlsRequirements derives the cert Secrets and CA bundles to check from the plan. Units
// without a member client are skipped. Missing L1/L3 Secrets are already reported by the
// reconcile, so those requirements leave ReportMissing false.
func (r *MongoDBSearchReconcileHelper) tlsRequirements(plan reconcilePlan) ([]certRequirement, []caRequirement) {
	search := r.mdbSearch
	internal := !search.IsExternalMongoDBSource()
	sourceTLS := r.db.TLSConfig()

	clusterDomain := "cluster.local"
	if s, ok := r.db.(ClusterDomainSource); ok {
		clusterDomain = s.ClusterDomain()
	}
	// mongos dials the first shard's proxy Service when there is no LB; see GetMongosConfigParametersForSharded.
	firstShard := ""
	if s, ok := r.db.(SearchSourceShardedDeployment); ok && len(s.GetShardNames()) > 0 {
		firstShard = s.GetShardNames()[0]
	}

	// Without an LB mongod verifies mongot directly. A managed LB (Envoy) verifies it with the
	// source CA. An unmanaged LB may terminate TLS with a CA and EKU policy the operator can't see.
	noLB := !search.IsLBModeManaged() && !search.IsLBModeUnmanaged()
	chainCertain := search.IsLBModeManaged() || (internal && noLB)

	var certs []certRequirement
	var cas []caRequirement
	seenClusters := map[int]bool{}
	for _, u := range plan.units {
		if u.client == nil {
			continue
		}
		cluster := clusterRef{Name: u.clusterName, Index: u.clusterIndex, Client: u.client}
		if search.IsTLSConfigured() {
			certs = append(certs, certRequirement{
				Role:              roleMongotServer,
				Secret:            u.tlsResource.TLSSecretNamespacedName(),
				Cluster:           cluster,
				ShardName:         u.shardName,
				PasswordSecret:    search.GrpcKeyFilePasswordSecret(),
				AllowEncryptedKey: true,
				Usage:             x509.ExtKeyUsageServerAuth,
				UsageCertain:      noLB,
				ChainCertain:      chainCertain,
				Names:             mongotServerNames(search, u, clusterDomain, firstShard, internal),
			})
		}

		if seenClusters[u.clusterIndex] {
			continue
		}
		seenClusters[u.clusterIndex] = true
		if search.HasScramClientCert() && sourceTLS != nil {
			certs = append(certs, mongotClientCertRequirement(roleMongotClient, search.ScramClientCertSecret(), search.ScramKeyFilePasswordSecret(), cluster, internal))
		}
		if search.IsX509Auth() {
			certs = append(certs, mongotClientCertRequirement(roleMongotX509Client, search.X509ClientCertSecret(), search.X509KeyFilePasswordSecret(), cluster, internal))
		}
		if sourceTLS != nil {
			cas = append(cas, caRequirement{Role: caRoleSource, Ref: sourceTLS.CARef(), Cluster: cluster, ReportMissing: true})
		}
		if search.IsOIDCAuth() && search.Spec.Source.OIDC.IdPCAConfigMapRef.Name != "" {
			cas = append(cas, caRequirement{
				Role: caRoleOIDC,
				Ref: SourceCARef{
					Kind: watch.ConfigMap,
					Name: types.NamespacedName{Namespace: search.Namespace, Name: search.Spec.Source.OIDC.IdPCAConfigMapRef.Name},
					Key:  OIDCIdPCAConfigMapKey,
				},
				Cluster: cluster,
			})
		}
	}

	if search.IsTLSConfigured() && search.IsLBModeManaged() {
		certs = append(certs, r.envoyCertRequirements(plan, clusterDomain, internal)...)
	}

	slices.SortStableFunc(certs, func(a, b certRequirement) int {
		return cmp.Or(cmp.Compare(a.Role, b.Role), cmp.Compare(a.Cluster.Index, b.Cluster.Index), cmp.Compare(a.ShardName, b.ShardName))
	})
	slices.SortStableFunc(cas, func(a, b caRequirement) int {
		return cmp.Or(cmp.Compare(a.Role, b.Role), cmp.Compare(a.Cluster.Index, b.Cluster.Index))
	})
	return certs, cas
}

// mongotServerNames returns the names mongod/mongos dial for this unit's mongot, built with the
// same helpers that write mongotHost. Only internal sources without an LB are certain: behind an
// LB the client dials the LB, and an external source's mongotHost is customer-set.
func mongotServerNames(search *searchv1.MongoDBSearch, u reconcileUnit, clusterDomain, firstShard string, internal bool) []requiredName {
	noLB := !search.IsLBModeManaged() && !search.IsLBModeUnmanaged()
	if noLB && !internal {
		return nil
	}
	if u.shardName == "" {
		return []requiredName{{Host: tls.StripPort(mongotHostAndPort(search, clusterDomain, u.clusterIndex)), Certain: noLB}}
	}
	names := []requiredName{{Host: tls.StripPort(mongotEndpointForShard(search, u.shardName, clusterDomain, u.clusterIndex)), Certain: noLB}}
	if noLB && u.shardName == firstShard {
		names = append(names, requiredName{Host: tls.StripPort(proxyServiceHostAndPortForShard(search, u.clusterIndex, firstShard, clusterDomain)), Certain: true})
	}
	return names
}

// envoyCertRequirements returns the managed LB's server and client certs, one of each per cluster.
// The server cert must cover what mongod/mongos dial: for an internal source the mongotHost the
// operator writes, for an external source each route's SNI. The external cluster-level route is
// uncertain because mongos may be configured to dial a shard route instead.
func (r *MongoDBSearchReconcileHelper) envoyCertRequirements(plan reconcilePlan, clusterDomain string, internal bool) []certRequirement {
	search := r.mdbSearch
	var shardNames []string
	sharded := false
	if s, ok := r.db.(SearchSourceShardedDeployment); ok {
		shardNames, sharded = s.GetShardNames(), true
	}

	var certs []certRequirement
	seenClusters := map[int]bool{}
	for _, u := range plan.units {
		if u.client == nil || seenClusters[u.clusterIndex] {
			continue
		}
		seenClusters[u.clusterIndex] = true
		cluster := clusterRef{Name: u.clusterName, Index: u.clusterIndex, Client: u.client}

		var names []requiredName
		switch {
		case internal && !sharded:
			names = append(names, requiredName{Host: mongotHostAndPort(search, clusterDomain, u.clusterIndex), Certain: true})
		case internal:
			for _, shard := range shardNames {
				names = append(names, requiredName{Host: mongotEndpointForShard(search, shard, clusterDomain, u.clusterIndex), Certain: true})
			}
			// The sharded cluster controller writes mongos's mongotHost with clusterName "".
			names = append(names, requiredName{Host: mongotEndpointForClusterLevel(search, u.clusterIndex, "", clusterDomain), Certain: true})
		case !sharded:
			names = append(names, requiredName{Host: EnvoyReplicaSetRouteSNI(search, u.clusterIndex, u.clusterName), Certain: true})
		default:
			for _, shard := range shardNames {
				names = append(names, requiredName{Host: EnvoyShardRouteSNI(search, u.clusterIndex, u.clusterName, shard), Certain: true})
			}
			names = append(names, requiredName{Host: EnvoyClusterLevelRouteSNI(search, u.clusterIndex, u.clusterName)})
		}
		for i := range names {
			names[i].Host = tls.StripPort(names[i].Host)
		}

		certs = append(certs,
			certRequirement{
				Role:          roleEnvoyServer,
				Secret:        search.LoadBalancerServerCert(u.clusterIndex),
				Cluster:       cluster,
				ReportMissing: true,
				Usage:         x509.ExtKeyUsageServerAuth,
				UsageCertain:  true,
				ChainCertain:  internal,
				Names:         names,
			},
			certRequirement{
				Role:          roleEnvoyClient,
				Secret:        search.LoadBalancerClientCert(u.clusterIndex),
				Cluster:       cluster,
				ReportMissing: true,
				Usage:         x509.ExtKeyUsageClientAuth,
				ChainCertain:  true,
			},
		)
	}
	return certs
}

func mongotClientCertRequirement(role certRole, secret, password types.NamespacedName, cluster clusterRef, internal bool) certRequirement {
	return certRequirement{
		Role:              role,
		Secret:            secret,
		Cluster:           cluster,
		PasswordSecret:    password,
		AllowEncryptedKey: true,
		Usage:             x509.ExtKeyUsageClientAuth,
		UsageCertain:      true,
		ChainCertain:      internal,
	}
}
