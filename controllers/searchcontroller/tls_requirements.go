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

// tlsRequirementContext holds the facts every requirement of one tlsRequirements call depends on.
type tlsRequirementContext struct {
	search        *searchv1.MongoDBSearch
	internal      bool
	noLB          bool
	clusterDomain string
	sharded       bool
	shardNames    []string
}

func (r *MongoDBSearchReconcileHelper) newTLSRequirementContext() tlsRequirementContext {
	search := r.mdbSearch
	rc := tlsRequirementContext{
		search:        search,
		internal:      !search.IsExternalMongoDBSource(),
		noLB:          !search.IsLBModeManaged() && !search.IsLBModeUnmanaged(),
		clusterDomain: r.db.ClusterDomain(),
	}
	if s, ok := r.db.(SearchSourceShardedDeployment); ok {
		rc.sharded, rc.shardNames = true, s.GetShardNames()
	}
	return rc
}

// firstShard is the shard whose proxy Service mongos dials when there is no LB; see
// GetMongosConfigParametersForSharded.
func (rc tlsRequirementContext) firstShard() string {
	if len(rc.shardNames) == 0 {
		return ""
	}
	return rc.shardNames[0]
}

func (u reconcileUnit) cluster() clusterRef {
	return clusterRef{Name: u.clusterName, Index: u.clusterIndex, Client: u.client}
}

// planClusters returns each member cluster of the plan that has a client, once, in plan order.
func planClusters(plan reconcilePlan) []clusterRef {
	var clusters []clusterRef
	seen := map[int]bool{}
	for _, u := range plan.units {
		if u.client == nil || seen[u.clusterIndex] {
			continue
		}
		seen[u.clusterIndex] = true
		clusters = append(clusters, u.cluster())
	}
	return clusters
}

// tlsRequirements derives the cert Secrets and CA bundles to check from the plan. Units
// without a member client are skipped. Missing L1/L3 Secrets are already reported by the
// reconcile, so those requirements leave ReportMissing false.
func (r *MongoDBSearchReconcileHelper) tlsRequirements(plan reconcilePlan) ([]certRequirement, []caRequirement) {
	search := r.mdbSearch
	rc := r.newTLSRequirementContext()
	sourceTLS := r.db.TLSConfig()

	// Without an LB mongod verifies mongot directly. A managed LB (Envoy) verifies it with the
	// source CA. An unmanaged LB may terminate TLS with a CA and EKU policy the operator can't see.
	chainCertain := search.IsLBModeManaged() || (rc.internal && rc.noLB)

	var certs []certRequirement
	if search.IsTLSConfigured() {
		for _, u := range plan.units {
			if u.client == nil {
				continue
			}
			certs = append(certs, certRequirement{
				Role:              roleMongotServer,
				Secret:            u.tlsResource.TLSSecretNamespacedName(),
				Cluster:           u.cluster(),
				ShardName:         u.shardName,
				PasswordSecret:    search.GrpcKeyFilePasswordSecret(),
				AllowEncryptedKey: true,
				Usage:             x509.ExtKeyUsageServerAuth,
				UsageCertain:      rc.noLB,
				ChainCertain:      chainCertain,
				Names:             rc.mongotServerNames(u),
			})
		}
	}

	clusters := planClusters(plan)
	var cas []caRequirement
	for _, cluster := range clusters {
		if search.HasScramClientCert() && sourceTLS != nil {
			certs = append(certs, mongotClientCertRequirement(roleMongotClient, search.ScramClientCertSecret(), search.ScramKeyFilePasswordSecret(), cluster, rc.internal))
		}
		if search.IsX509Auth() {
			certs = append(certs, mongotClientCertRequirement(roleMongotX509Client, search.X509ClientCertSecret(), search.X509KeyFilePasswordSecret(), cluster, rc.internal))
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
		certs = append(certs, rc.envoyCertRequirements(clusters)...)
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
func (rc tlsRequirementContext) mongotServerNames(u reconcileUnit) []requiredName {
	if rc.noLB && !rc.internal {
		return nil
	}
	if u.shardName == "" {
		return []requiredName{{Host: tls.StripPort(mongotHostAndPort(rc.search, rc.clusterDomain, u.clusterIndex)), Certain: rc.noLB}}
	}
	names := []requiredName{{Host: tls.StripPort(mongotEndpointForShard(rc.search, u.shardName, rc.clusterDomain, u.clusterIndex)), Certain: rc.noLB}}
	if firstShard := rc.firstShard(); rc.noLB && u.shardName == firstShard {
		names = append(names, requiredName{Host: tls.StripPort(proxyServiceHostAndPortForShard(rc.search, u.clusterIndex, firstShard, rc.clusterDomain)), Certain: true})
	}
	return names
}

// envoyCertRequirements returns the managed LB's server and client certs, one of each per cluster.
// The server cert must cover what mongod/mongos dial: for an internal source the mongotHost the
// operator writes, for an external source each route's SNI. The external cluster-level route is
// uncertain because mongos may be configured to dial a shard route instead.
func (rc tlsRequirementContext) envoyCertRequirements(clusters []clusterRef) []certRequirement {
	search := rc.search
	var certs []certRequirement
	for _, cluster := range clusters {
		var names []requiredName
		switch {
		case rc.internal && !rc.sharded:
			names = append(names, requiredName{Host: mongotHostAndPort(search, rc.clusterDomain, cluster.Index), Certain: true})
		case rc.internal:
			for _, shard := range rc.shardNames {
				names = append(names, requiredName{Host: mongotEndpointForShard(search, shard, rc.clusterDomain, cluster.Index), Certain: true})
			}
			// The sharded cluster controller writes mongos's mongotHost with clusterName "".
			names = append(names, requiredName{Host: mongotEndpointForClusterLevel(search, cluster.Index, "", rc.clusterDomain), Certain: true})
		case !rc.sharded:
			names = append(names, requiredName{Host: EnvoyReplicaSetRouteSNI(search, cluster.Index, cluster.Name), Certain: true})
		default:
			for _, shard := range rc.shardNames {
				names = append(names, requiredName{Host: EnvoyShardRouteSNI(search, cluster.Index, cluster.Name, shard), Certain: true})
			}
			names = append(names, requiredName{Host: EnvoyClusterLevelRouteSNI(search, cluster.Index, cluster.Name)})
		}
		for i := range names {
			names[i].Host = tls.StripPort(names[i].Host)
		}

		certs = append(certs,
			certRequirement{
				Role:          roleEnvoyServer,
				Secret:        search.LoadBalancerServerCert(cluster.Index),
				Cluster:       cluster,
				ReportMissing: true,
				Usage:         x509.ExtKeyUsageServerAuth,
				UsageCertain:  true,
				ChainCertain:  rc.internal,
				Names:         names,
			},
			certRequirement{
				Role:          roleEnvoyClient,
				Secret:        search.LoadBalancerClientCert(cluster.Index),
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
