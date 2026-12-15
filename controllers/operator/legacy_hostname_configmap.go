package operator

import (
	"context"
	"slices"

	"go.uber.org/zap"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"

	mdbmultiv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdbmulti"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
)

// legacyHostnameConfigMapName names the ConfigMap that older operator versions mounted into
// database pods to pass the agent hostname. The operator no longer creates it.
func legacyHostnameConfigMapName(resourceName string) string {
	return resourceName + "-hostname-override"
}

// deleteLegacyHostnameConfigMap removes the legacy hostname ConfigMap once none of the given
// StatefulSets can start a pod that mounts it: a pod recreated from the old spec cannot start
// without it. Pass no StatefulSets when they are being deleted. Failures are logged and retried on
// the next reconcile.
func deleteLegacyHostnameConfigMap(ctx context.Context, c kubernetesClient.Client, namespace, resourceName string, stsNames []string, log *zap.SugaredLogger) {
	name := legacyHostnameConfigMapName(resourceName)
	cm, err := c.GetConfigMap(ctx, kube.ObjectKey(namespace, name))
	if apiErrors.IsNotFound(err) {
		return
	}
	if err != nil {
		log.Warnf("Could not read the legacy ConfigMap %s/%s: %s", namespace, name, err)
		return
	}

	for _, stsName := range stsNames {
		sts, err := c.GetStatefulSet(ctx, kube.ObjectKey(namespace, stsName))
		if apiErrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			log.Warnf("Could not read StatefulSet %s/%s before deleting the legacy ConfigMap %s: %s", namespace, stsName, name, err)
			return
		}
		if mountsConfigMap(sts, name) || !rolledOut(sts) {
			log.Debugf("Keeping the legacy ConfigMap %s/%s until StatefulSet %s has rolled out", namespace, name, stsName)
			return
		}
	}

	if err := c.Delete(ctx, &cm, client.Preconditions{UID: &cm.UID}); err != nil {
		if !apiErrors.IsNotFound(err) && !apiErrors.IsConflict(err) {
			log.Warnf("Could not delete the legacy ConfigMap %s/%s: %s", namespace, name, err)
		}
		return
	}
	log.Infof("Deleted the legacy ConfigMap %s/%s", namespace, name)
}

// rolledOut also requires Status.Replicas to match, so pods left over from a scale-down are gone too.
func rolledOut(sts appsv1.StatefulSet) bool {
	return sts.Spec.Replicas != nil && sts.Status.Replicas == *sts.Spec.Replicas && statefulset.IsReady(sts, int(*sts.Spec.Replicas))
}

func mountsConfigMap(sts appsv1.StatefulSet, configMapName string) bool {
	return slices.ContainsFunc(sts.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool {
		return v.ConfigMap != nil && v.ConfigMap.Name == configMapName
	})
}

// deleteLegacyHostnameConfigMaps cleans up every reachable member cluster. A cluster with no
// StatefulSet of this resource left is skipped, because its old pods may still be running.
func (r *ShardedClusterReconcileHelper) deleteLegacyHostnameConfigMaps(ctx context.Context, log *zap.SugaredLogger) {
	stsNames := map[string][]string{}
	for shardIdx := 0; shardIdx < r.maxShardCount(); shardIdx++ {
		for _, memberCluster := range r.shardsMemberClustersMap[shardIdx] {
			stsNames[memberCluster.Name] = append(stsNames[memberCluster.Name], r.GetShardStsName(shardIdx, memberCluster))
		}
	}
	for _, memberCluster := range r.configSrvMemberClusters {
		stsNames[memberCluster.Name] = append(stsNames[memberCluster.Name], r.GetConfigSrvStsName(memberCluster))
	}
	for _, memberCluster := range r.mongosMemberClusters {
		stsNames[memberCluster.Name] = append(stsNames[memberCluster.Name], r.GetMongosStsName(memberCluster))
	}

	for _, memberCluster := range getHealthyMemberClusters(r.allMemberClusters) {
		if len(stsNames[memberCluster.Name]) == 0 {
			continue
		}
		deleteLegacyHostnameConfigMap(ctx, memberCluster.Client, r.sc.Namespace, r.sc.Name, stsNames[memberCluster.Name], log)
	}
}

func (r *ReconcileMongoDbMultiReplicaSet) deleteLegacyHostnameConfigMaps(ctx context.Context, mrs mdbmultiv1.MongoDBMultiCluster, log *zap.SugaredLogger) {
	clusterSpecList, err := mrs.GetClusterSpecItems()
	if err != nil {
		log.Warnf("Could not list the member clusters to delete the legacy hostname ConfigMaps: %s", err)
		return
	}
	failedClusterNames, err := mrs.GetFailedClusterNames()
	if err != nil {
		log.Warnf("Could not list the failed member clusters: %s", err)
	}

	for _, item := range clusterSpecList {
		memberClient, ok := r.memberClusterClientsMap[item.ClusterName]
		if !ok || slices.Contains(failedClusterNames, item.ClusterName) {
			continue
		}
		stsName := mrs.MultiStatefulsetName(mrs.ClusterNum(item.ClusterName))
		deleteLegacyHostnameConfigMap(ctx, memberClient, mrs.Namespace, mrs.Name, []string{stsName}, log)
	}
}
