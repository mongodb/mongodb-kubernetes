package searchcontroller

import (
	"fmt"

	"k8s.io/apimachinery/pkg/types"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	searchv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/search"
	"github.com/mongodb/mongodb-kubernetes/controllers/operator/watch"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
)

func NewExternalSearchSource(namespace string, spec *searchv1.ExternalMongoDBSource) SearchSourceDBResource {
	return &externalSearchResource{namespace: namespace, spec: spec}
}

// externalSearchResource implements SearchSourceDBResource for deployments managed outside the Kubernetes cluster.
type externalSearchResource struct {
	namespace string
	spec      *searchv1.ExternalMongoDBSource
}

func (r *externalSearchResource) ResourceType() mdbv1.ResourceType {
	return mdbv1.ReplicaSet
}

func (r *externalSearchResource) Validate() error {
	// We don't know anything about the external MongoDB deployment, so we can't validate it.
	// Perhaps in the future the Operator could attempt to connect to the external MongoDB instance
	// and validate its configuration.
	return nil
}

func (r *externalSearchResource) TLSConfig() *TLSSourceConfig {
	if r.spec.TLS == nil {
		return nil
	}

	return &TLSSourceConfig{
		CAFileName: tlsCACertName,
		CAVolume:   statefulset.CreateVolumeFromConfigMap("ca", r.spec.TLS.CA.Name),
		CARef:      SourceCARef{Kind: watch.ConfigMap, Name: types.NamespacedName{Namespace: r.namespace, Name: r.spec.TLS.CA.Name}, Key: tlsCACertName},
		ResourcesToWatch: map[watch.Type][]types.NamespacedName{
			watch.ConfigMap: {
				{Namespace: r.namespace, Name: r.spec.TLS.CA.Name},
			},
		},
	}
}

func (r *externalSearchResource) KeyfileSecretName() string {
	if r.spec.KeyFileSecretKeyRef != nil {
		return r.spec.KeyFileSecretKeyRef.Name
	}

	return ""
}

func (r *externalSearchResource) HostSeeds(shardName string) ([]string, error) {
	if shardName != "" {
		return nil, fmt.Errorf("shardName is not supported for replica set")
	}

	return r.spec.HostAndPorts, nil
}

func (r *externalSearchResource) ClusterDomain() string {
	return defaultClusterDomain
}
