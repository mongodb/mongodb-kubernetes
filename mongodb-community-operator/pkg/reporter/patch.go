package reporter

import (
	"context"
	"encoding/json"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ExecutionAnnotation carries the agent's execution state on the reporter's own Pod.
const ExecutionAnnotation = "agent.mongodb.com/execution"

// patchExecutionAnnotation uses a merge patch so annotations written by others are kept. The Pod UID makes a
// late patch from a replaced Pod fail instead of landing on its successor, which has the same name.
func patchExecutionAnnotation(ctx context.Context, client kubernetes.Interface, config Config, state ExecutionState) error {
	value, err := json.Marshal(state)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{
		"metadata": map[string]any{
			"uid": config.PodUID,
			"annotations": map[string]string{
				ExecutionAnnotation: string(value),
			},
		},
	})
	if err != nil {
		return err
	}
	_, err = client.CoreV1().Pods(config.PodNamespace).Patch(ctx, config.PodName, types.MergePatchType, payload, metav1.PatchOptions{})
	return err
}
