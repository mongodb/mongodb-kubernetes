package searchcontroller

import (
	"fmt"

	"github.com/blang/semver"
	"golang.org/x/xerrors"
	"k8s.io/apimachinery/pkg/types"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
	"github.com/mongodb/mongodb-kubernetes/pkg/util"
)

type EnterpriseResourceSearchSource struct {
	*mdbv1.MongoDB
}

func NewEnterpriseResourceSearchSource(mdb *mdbv1.MongoDB) SearchSourceDBResource {
	return EnterpriseResourceSearchSource{mdb}
}

func (r EnterpriseResourceSearchSource) HostSeeds(shardName string) ([]string, error) {
	if shardName != "" {
		return nil, fmt.Errorf("shardName is not supported for replica set")
	}
	clusterDomain := r.Spec.GetClusterDomain()
	seeds := make([]string, r.Spec.Members+len(r.Spec.ExternalMembers))
	for i := range r.Spec.Members {
		seeds[i] = fmt.Sprintf("%s-%d.%s.%s.svc.%s:%d", r.Name, i, r.ServiceName(), r.Namespace, clusterDomain, r.Spec.GetAdditionalMongodConfig().GetPortOrDefault())
	}
	for i, m := range r.Spec.ExternalMembers {
		seeds[r.Spec.Members+i] = m.Hostname
	}
	return seeds, nil
}

func (r EnterpriseResourceSearchSource) TLSConfig() *TLSSourceConfig {
	if !r.Spec.Security.IsTLSEnabled() {
		return nil
	}

	return &TLSSourceConfig{
		CAFileName: "ca-pem",
		CA: SourceCARef{
			Kind: watch.ConfigMap,
			Name: types.NamespacedName{Namespace: r.Namespace, Name: r.Spec.Security.TLSConfig.CA},
			Key:  "ca-pem",
		},
		CAVolume: statefulset.CreateVolumeFromConfigMap("ca", r.Spec.Security.TLSConfig.CA),
		ResourcesToWatch: map[watch.Type][]types.NamespacedName{
			watch.ConfigMap: {
				{Namespace: r.Namespace, Name: r.Spec.Security.TLSConfig.CA},
			},
		},
	}
}

func (r EnterpriseResourceSearchSource) KeyfileSecretName() string {
	return fmt.Sprintf("%s-%s", r.Name, MongotKeyfileFilename)
}

func (r EnterpriseResourceSearchSource) ResourceType() mdbv1.ResourceType {
	return r.GetResourceType()
}

func (r EnterpriseResourceSearchSource) Validate() error {
	version, err := semver.ParseTolerant(util.StripEnt(r.Spec.GetMongoDBVersion()))
	if err != nil {
		return xerrors.Errorf("error parsing MongoDB version '%s': %w", r.Spec.GetMongoDBVersion(), err)
	} else if version.LT(semver.MustParse("8.2.0")) {
		return xerrors.New("MongoDB version must be 8.2.0 or higher")
	}

	if r.Spec.GetTopology() != mdbv1.ClusterTopologySingleCluster {
		return xerrors.Errorf("MongoDBSearch is only supported for %s topology", mdbv1.ClusterTopologySingleCluster)
	}

	if r.GetResourceType() != mdbv1.ReplicaSet {
		return xerrors.Errorf("MongoDBSearch is only supported for %s resources", mdbv1.ReplicaSet)
	}

	if err := validateSearchSourceExternalDomain(&r.Spec); err != nil {
		return err
	}

	// No auth-mode check here: this adapter wraps the source MongoDB only and cannot see the
	// search resource's auth mode. The SCRAM-on-source requirement lives in the reconcile-level
	// validateSCRAMAuthSource, which exempts x509/OIDC searches.
	return nil
}

func (r EnterpriseResourceSearchSource) ClusterDomain() string {
	return r.Spec.GetClusterDomain()
}
