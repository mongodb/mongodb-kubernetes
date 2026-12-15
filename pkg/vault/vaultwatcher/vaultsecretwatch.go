package vaultwatcher

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"go.uber.org/zap"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	mdbv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/mdb"
	omv1 "github.com/mongodb/mongodb-kubernetes/api/mongodb/v1/om"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/vault"
)

func WatchSecretChangeForMDB(ctx context.Context, log *zap.SugaredLogger, watchChannel chan event.GenericEvent, k8sClient kubernetesClient.Client, vaultClient *vault.VaultClient, resourceType mdbv1.ResourceType) {
	for {
		if ctx.Err() != nil {
			return
		}
		mdbList := &mdbv1.MongoDBList{}
		err := k8sClient.List(ctx, mdbList, &client.ListOptions{Namespace: ""})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Errorf("failed to fetch MongoDBList from Kubernetes: %s", err)
		}

		for n, mdb := range mdbList.Items {
			// check if we care about the resource type, if not return early
			if mdb.Spec.ResourceType != resourceType {
				continue
			}
			// the credentials secret is mandatory and stored in a different path
			path := fmt.Sprintf("%s/%s/%s", vaultClient.OperatorScretMetadataPath(), mdb.Namespace, mdb.Spec.Credentials)
			latestResourceVersion, currentResourceVersion := getCurrentAndLatestVersion(vaultClient, path, mdb.Spec.Credentials, mdb.Annotations, log)
			if latestResourceVersion > currentResourceVersion {
				if !sendEvent(ctx, watchChannel, event.GenericEvent{Object: &mdbList.Items[n]}) {
					return
				}
				break
			}

			for _, secretName := range mdb.GetSecretsMountedIntoDBPod(mdb.Status.ProjectId) {
				path := fmt.Sprintf("%s/%s/%s", vaultClient.DatabaseSecretMetadataPath(), mdb.Namespace, secretName)
				latestResourceVersion, currentResourceVersion := getCurrentAndLatestVersion(vaultClient, path, secretName, mdb.Annotations, log)

				if latestResourceVersion > currentResourceVersion {
					if !sendEvent(ctx, watchChannel, event.GenericEvent{Object: &mdbList.Items[n]}) {
						return
					}
					break
				}
			}
		}

		if !waitForNextPoll(ctx) {
			return
		}
	}
}

func WatchSecretChangeForOM(ctx context.Context, log *zap.SugaredLogger, watchChannel chan event.GenericEvent, k8sClient kubernetesClient.Client, vaultClient *vault.VaultClient) {
	for {
		if ctx.Err() != nil {
			return
		}
		omList := &omv1.MongoDBOpsManagerList{}
		err := k8sClient.List(ctx, omList, &client.ListOptions{Namespace: ""})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Errorf("failed to fetch MongoDBOpsManagerList from Kubernetes: %s", err)
		}

		triggeredReconciliation := false
		for n, om := range omList.Items {
			for _, secretName := range om.GetSecretsMountedIntoPod() {
				path := fmt.Sprintf("%s/%s/%s", vaultClient.OpsManagerSecretMetadataPath(), om.Namespace, secretName)
				latestResourceVersion, currentResourceVersion := getCurrentAndLatestVersion(vaultClient, path, secretName, om.Annotations, log)

				if latestResourceVersion > currentResourceVersion {
					if !sendEvent(ctx, watchChannel, event.GenericEvent{Object: &omList.Items[n]}) {
						return
					}
					triggeredReconciliation = true
					break
				}
			}
			if triggeredReconciliation {
				break
			}
			if om.IsInternalAppDB() {
				for _, secretName := range om.Spec.AppDB.GetSecretsMountedIntoPod() {
					path := fmt.Sprintf("%s/%s/%s", vaultClient.AppDBSecretMetadataPath(), om.Namespace, secretName)
					latestResourceVersion, currentResourceVersion := getCurrentAndLatestVersion(vaultClient, path, secretName, om.Annotations, log)

					if latestResourceVersion > currentResourceVersion {
						if !sendEvent(ctx, watchChannel, event.GenericEvent{Object: &omList.Items[n]}) {
							return
						}
						break
					}
				}
			}
		}

		if !waitForNextPoll(ctx) {
			return
		}
	}
}

func sendEvent(ctx context.Context, watchChannel chan event.GenericEvent, watchEvent event.GenericEvent) bool {
	select {
	case watchChannel <- watchEvent:
		return true
	case <-ctx.Done():
		return false
	}
}

func waitForNextPoll(ctx context.Context) bool {
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func getCurrentAndLatestVersion(vaultClient *vault.VaultClient, path string, annotationKey string, annotations map[string]string, log *zap.SugaredLogger) (int, int) {
	latestResourceVersion, err := vaultClient.ReadSecretVersion(path)
	if err != nil {
		log.Errorf("failed to fetch secret revision for the path %s, err: %v", path, err)
	}

	// read the secret version from the annotation
	currentResourceAnnotation := annotations[annotationKey]

	var currentResourceVersion int
	if currentResourceAnnotation == "" {
		currentResourceVersion = latestResourceVersion
	} else {
		currentResourceVersion, _ = strconv.Atoi(currentResourceAnnotation)
	}

	return latestResourceVersion, currentResourceVersion
}
