package k8s

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// refreshProjection is a hint, not delivery evidence. Only a permission denial
// changes the caller's polling policy; normal kubelet reconciliation continues.
func (c *Client) refreshProjection(ctx context.Context, ownership map[string]string) (forbidden bool) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	pods := c.clientset.CoreV1().Pods(c.namespace)
	selector := labels.SelectorFromSet(ownership)
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err == nil {
		for i := range list.Items {
			p := &list.Items[i]
			if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning || p.ResourceVersion == "" || !selector.Matches(labels.Set(p.Labels)) {
				continue
			}
			patch := map[string]any{"metadata": map[string]any{
				"resourceVersion": p.ResourceVersion,
				"annotations":     map[string]string{"agentplatform.io/projection-sync": p.ResourceVersion},
			}}
			var body []byte
			body, err = json.Marshal(patch)
			if err == nil {
				_, err = pods.Patch(ctx, p.Name, types.MergePatchType, body, metav1.PatchOptions{})
			}
			break
		}
	}
	if err != nil {
		slog.WarnContext(ctx, "Pod projection hint skipped", "worker", ownership[LabelWorker], "reason", apierrors.ReasonForError(err))
	}
	return apierrors.IsForbidden(err)
}
