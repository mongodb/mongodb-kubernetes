package operator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/mongodb/mongodb-kubernetes/controllers/operator/mock"
	"github.com/mongodb/mongodb-kubernetes/pkg/kube"
	kubernetesClient "github.com/mongodb/mongodb-kubernetes/pkg/kube/client"
	"github.com/mongodb/mongodb-kubernetes/pkg/statefulset"
)

func TestDeleteLegacyHostnameConfigMap(t *testing.T) {
	const (
		namespace = mock.TestNamespace
		name      = "my-rs"
	)
	legacyVolume := statefulset.CreateVolumeFromConfigMap(legacyHostnameConfigMapName(name), legacyHostnameConfigMapName(name))

	testCases := map[string]struct {
		volumes       []corev1.Volume
		updated       int32
		leftoverPods  int32
		noStatefulSet bool
		stsNames      []string
		deleted       bool
	}{
		"rolled out":                         {updated: 3, stsNames: []string{name}, deleted: true},
		"pods still on the old spec":         {updated: 2, stsNames: []string{name}},
		"scale-down pods still terminating":  {updated: 3, leftoverPods: 1, stsNames: []string{name}},
		"template still mounts it":           {volumes: []corev1.Volume{legacyVolume}, updated: 3, stsNames: []string{name}},
		"StatefulSet already gone":           {noStatefulSet: true, stsNames: []string{name}, deleted: true},
		"resource deleted, nothing to check": {volumes: []corev1.Volume{legacyVolume}, updated: 2, deleted: true},
	}
	for testName, tc := range testCases {
		t.Run(testName, func(t *testing.T) {
			ctx := t.Context()
			kubeClient := kubernetesClient.NewClient(mock.NewEmptyFakeClientBuilder().WithStatusSubresource(&appsv1.StatefulSet{}).Build())
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: legacyHostnameConfigMapName(name), Namespace: namespace}}
			require.NoError(t, kubeClient.Create(ctx, cm))

			if !tc.noStatefulSet {
				replicas := int32(3)
				sts := &appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
					Spec: appsv1.StatefulSetSpec{
						Replicas: &replicas,
						Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: tc.volumes}},
					},
				}
				require.NoError(t, kubeClient.Create(ctx, sts))
				sts.Status = appsv1.StatefulSetStatus{Replicas: replicas + tc.leftoverPods, UpdatedReplicas: tc.updated, ReadyReplicas: 3, ObservedGeneration: sts.Generation}
				require.NoError(t, kubeClient.Status().Update(ctx, sts))
			}

			deleteLegacyHostnameConfigMap(ctx, kubeClient, namespace, name, tc.stsNames, zap.S())

			_, err := kubeClient.GetConfigMap(ctx, kube.ObjectKey(namespace, legacyHostnameConfigMapName(name)))
			if tc.deleted {
				assert.True(t, apiErrors.IsNotFound(err), "the legacy ConfigMap must be deleted")
			} else {
				assert.NoError(t, err, "the legacy ConfigMap must be kept")
			}
		})
	}
}
