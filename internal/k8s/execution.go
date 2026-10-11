package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/lorelum/agent-platform/internal/storage"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const ExecutionNamespace = "agent-executions"
const executionSelector = "app.kubernetes.io/name=ap-execution,app.kubernetes.io/part-of=agent-platform"

// ExecutionObservation keeps client-go details inside the Kubernetes boundary.
type ExecutionObservation struct {
	UID, IP                              string
	InputsWaiting, TaskStarted, Deadline bool
	Termination                          *storage.Termination
}
type ExecutionSecret struct {
	UID string
	Key []byte
}

type ExecutionOperator interface {
	CreateExecutionSecret(context.Context, string, []byte, []byte) (string, error)
	CreateExecutionPod(context.Context, ExecutionPodSpec) (ExecutionObservation, error)
	ObserveExecution(context.Context, ExecutionPodSpec, string) (ExecutionObservation, error)
	ReadExecutionSecret(context.Context, string, string, string) (ExecutionSecret, error)
	DeleteExecutionPod(context.Context, string, string) error
	DeleteExecutionSecret(context.Context, string, string) error
	ListExecutionPods(context.Context) (map[string]string, error)
	ListExecutionSecrets(context.Context) (map[string]string, error)
}

func executionName(id string) string { return "ap-" + id }
func (c *Client) CreateExecutionSecret(ctx context.Context, id string, token, key []byte) (string, error) {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: executionName(id), Namespace: ExecutionNamespace, Labels: map[string]string{"app.kubernetes.io/name": "ap-execution", "app.kubernetes.io/part-of": "agent-platform", "execution-id": id}}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"token": token, "key": key}}
	out, err := c.clientset.CoreV1().Secrets(ExecutionNamespace).Create(ctx, secret, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("create execution secret: %w", err)
	}
	if out.UID == "" {
		return "", fmt.Errorf("execution Secret UID missing")
	}
	return string(out.UID), nil
}
func (c *Client) CreateExecutionPod(ctx context.Context, s ExecutionPodSpec) (ExecutionObservation, error) {
	out, err := c.clientset.CoreV1().Pods(ExecutionNamespace).Create(ctx, executionPod(s), metav1.CreateOptions{})
	if err != nil {
		// A failed create response is ambiguous. One stable-name read, never another create.
		p, getErr := c.clientset.CoreV1().Pods(ExecutionNamespace).Get(ctx, s.Name, metav1.GetOptions{})
		if getErr == nil {
			if p.UID == "" || !executionOwned(p.Labels, s.ID) || !equality.Semantic.DeepDerivative(executionPod(s).Spec, p.Spec) {
				return ExecutionObservation{}, ErrConflict
			}
			return observeExecutionPod(p), nil
		}
		return ExecutionObservation{}, errors.Join(fmt.Errorf("create execution pod: %w", err), getErr)
	}
	if out.UID == "" {
		return ExecutionObservation{}, fmt.Errorf("execution Pod UID missing")
	}
	return observeExecutionPod(out), nil
}
func executionOwned(labels map[string]string, id string) bool {
	return labels["app.kubernetes.io/name"] == "ap-execution" && labels["app.kubernetes.io/part-of"] == "agent-platform" && labels["execution-id"] == id
}
func (c *Client) ObserveExecution(ctx context.Context, spec ExecutionPodSpec, uid string) (ExecutionObservation, error) {
	p, err := c.clientset.CoreV1().Pods(ExecutionNamespace).Get(ctx, spec.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ExecutionObservation{}, ErrObjectNotFound
	}
	if err != nil {
		return ExecutionObservation{}, fmt.Errorf("get execution pod: %w", err)
	}
	if p.UID == "" || !executionOwned(p.Labels, spec.ID) || uid != "" && string(p.UID) != uid {
		return ExecutionObservation{}, ErrConflict
	}
	if uid == "" {
		if p.Spec.ActiveDeadlineSeconds == nil || *p.Spec.ActiveDeadlineSeconds < 1 || *p.Spec.ActiveDeadlineSeconds > spec.DeadlineSeconds {
			return ExecutionObservation{}, ErrConflict
		}
		spec.DeadlineSeconds = *p.Spec.ActiveDeadlineSeconds
		if !equality.Semantic.DeepDerivative(executionPod(spec).Spec, p.Spec) {
			return ExecutionObservation{}, ErrConflict
		}
	}
	return observeExecutionPod(p), nil
}
func observeExecutionPod(p *corev1.Pod) ExecutionObservation {
	o := ExecutionObservation{UID: string(p.UID), IP: p.Status.PodIP, Deadline: p.Status.Reason == "DeadlineExceeded"}
	for _, cs := range p.Status.InitContainerStatuses {
		if cs.Name == "inputs" && cs.State.Running != nil {
			o.InputsWaiting = true
		}
	}
	for _, cs := range p.Status.ContainerStatuses {
		if cs.Name != "task" {
			continue
		}
		o.TaskStarted = cs.State.Running != nil || cs.State.Terminated != nil
		if t := cs.State.Terminated; t != nil {
			exit := int(t.ExitCode)
			fact := &storage.Termination{At: storage.FormatTime(t.FinishedAt.Time), Source: "kubelet", Reason: "exited", ExitCode: &exit, OOM: t.Reason == "OOMKilled"}
			if t.Signal != 0 {
				fact.Signal = strconv.Itoa(int(t.Signal))
				fact.Reason = "signaled"
			}
			if fact.OOM {
				fact.Reason = "oom_killed"
			}
			if o.Deadline && p.Status.StartTime != nil && p.Spec.ActiveDeadlineSeconds != nil && !t.FinishedAt.Time.Before(p.Status.StartTime.Add(time.Duration(*p.Spec.ActiveDeadlineSeconds)*time.Second)) {
				fact.Reason = "deadline_exceeded"
			}
			o.Termination = fact
		}
	}
	return o
}
func (c *Client) ReadExecutionSecret(ctx context.Context, id, uid, hash string) (ExecutionSecret, error) {
	secret, err := c.clientset.CoreV1().Secrets(ExecutionNamespace).Get(ctx, executionName(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ExecutionSecret{}, ErrObjectNotFound
	}
	if err != nil {
		return ExecutionSecret{}, fmt.Errorf("get execution secret: %w", err)
	}
	digest := sha256.Sum256(secret.Data["token"])
	if secret.UID == "" || !executionOwned(secret.Labels, id) || uid != "" && string(secret.UID) != uid || hex.EncodeToString(digest[:]) != hash || len(secret.Data["key"]) < 32 {
		return ExecutionSecret{}, ErrConflict
	}
	return ExecutionSecret{UID: string(secret.UID), Key: append([]byte(nil), secret.Data["key"]...)}, nil
}
func (c *Client) DeleteExecutionPod(ctx context.Context, id, uid string) error {
	p, err := c.clientset.CoreV1().Pods(ExecutionNamespace).Get(ctx, executionName(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get execution pod for deletion: %w", err)
	}
	if !executionOwned(p.Labels, id) || uid != "" && string(p.UID) != uid {
		return ErrConflict
	}
	u := p.UID
	err = c.clientset.CoreV1().Pods(ExecutionNamespace).Delete(ctx, p.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &u}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete execution pod: %w", err)
	}
	return nil
}
func (c *Client) DeleteExecutionSecret(ctx context.Context, id, uid string) error {
	s, err := c.clientset.CoreV1().Secrets(ExecutionNamespace).Get(ctx, executionName(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get execution secret for deletion: %w", err)
	}
	if !executionOwned(s.Labels, id) || uid != "" && string(s.UID) != uid {
		return ErrConflict
	}
	u := s.UID
	err = c.clientset.CoreV1().Secrets(ExecutionNamespace).Delete(ctx, s.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &u}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete execution secret: %w", err)
	}
	_, err = c.clientset.CoreV1().Secrets(ExecutionNamespace).Get(ctx, s.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("confirm execution Secret deletion: %w", err)
	}
	return fmt.Errorf("execution Secret deletion pending: %w", ErrIncomplete)
}
func (c *Client) ListExecutionPods(ctx context.Context) (map[string]string, error) {
	list, err := c.clientset.CoreV1().Pods(ExecutionNamespace).List(ctx, metav1.ListOptions{LabelSelector: executionSelector})
	if err != nil {
		return nil, fmt.Errorf("list execution pods: %w", err)
	}
	out := map[string]string{}
	for _, p := range list.Items {
		if executionOwned(p.Labels, p.Labels["execution-id"]) && p.Name == executionName(p.Labels["execution-id"]) {
			out[p.Labels["execution-id"]] = string(p.UID)
		}
	}
	return out, nil
}

func (c *Client) ListExecutionSecrets(ctx context.Context) (map[string]string, error) {
	list, err := c.clientset.CoreV1().Secrets(ExecutionNamespace).List(ctx, metav1.ListOptions{LabelSelector: executionSelector})
	if err != nil {
		return nil, fmt.Errorf("list execution secrets: %w", err)
	}
	out := map[string]string{}
	for _, secret := range list.Items {
		id := secret.Labels["execution-id"]
		if secret.UID != "" && executionOwned(secret.Labels, id) && secret.Name == executionName(id) {
			out[id] = string(secret.UID)
		}
	}
	return out, nil
}
