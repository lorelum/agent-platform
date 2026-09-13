package k8s

import (
	"context"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// InspectWorker 读现网 worker 对象快照反推 WorkerSpec（adopt 纳管用，#91）。
// 纯读：不校验归属标签（那是 Adopt 的职责）、不修改任何对象。镜像必须是
// digest 形态（repo@sha256:…）——tag 形态会在后续 Adopt 的渲染校验中被拒。
func (c *Client) InspectWorker(ctx context.Context, containerID string) (WorkerSpec, error) {
	if containerID == "" {
		return WorkerSpec{}, fmt.Errorf("%w: inspect 缺少 container id", ErrInvalidSpec)
	}
	dep, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, containerID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return WorkerSpec{}, fmt.Errorf("%w: deployment %s", ErrObjectNotFound, containerID)
	}
	if err != nil {
		return WorkerSpec{}, fmt.Errorf("get deployment %s: %w", containerID, err)
	}
	if len(dep.Spec.Template.Spec.Containers) == 0 {
		return WorkerSpec{}, fmt.Errorf("%w: deployment %s 无容器定义", ErrInvalidSpec, containerID)
	}
	ctn := dep.Spec.Template.Spec.Containers[0]

	// 镜像拆分 repo@digest（无 "@" = tag/latest 形态，留给 Adopt 校验拒绝）。
	repository, digest := ctn.Image, ""
	if at := strings.LastIndex(ctn.Image, "@"); at > 0 {
		repository, digest = ctn.Image[:at], ctn.Image[at+1:]
	}

	// Secret 引用：env.valueFrom.secretKeyRef 反推（IPC_TOKEN_FILE 是静态值，
	// valueFrom 为空，自然跳过）。
	var secretRefs []SecretRef
	for _, env := range ctn.Env {
		if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
			continue
		}
		secretRefs = append(secretRefs, SecretRef{
			EnvVar:     env.Name,
			SecretName: env.ValueFrom.SecretKeyRef.Name,
			Key:        env.ValueFrom.SecretKeyRef.Key,
		})
	}

	cm, err := c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, containerID+"-config", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return WorkerSpec{}, fmt.Errorf("%w: configmap %s-config", ErrObjectNotFound, containerID)
	}
	if err != nil {
		return WorkerSpec{}, fmt.Errorf("get configmap %s-config: %w", containerID, err)
	}

	name := dep.Annotations[AnnotationDisplayName]
	if name == "" {
		name = containerID
	}
	return WorkerSpec{
		ContainerID: containerID,
		Name:        name,
		Framework:   dep.Labels[LabelFramework],
		Namespace:   c.namespace,
		Image:       ImageSpec{Repository: repository, Digest: digest},
		Resources: ResourceSpec{
			Requests: ResourceValues{CPU: ctn.Resources.Requests.Cpu().String(), Memory: ctn.Resources.Requests.Memory().String()},
			Limits:   ResourceValues{CPU: ctn.Resources.Limits.Cpu().String(), Memory: ctn.Resources.Limits.Memory().String()},
		},
		Config: ConfigProjection{
			ConfigTOML:        cm.Data[CMKeyConfigTOML],
			ModelCatalogJSON:  cm.Data[CMKeyModelCatalogJSON],
			PaseoConfigJSON:   cm.Data[CMKeyPaseoConfigJSON],
			DesiredConfigJSON: cm.Data[CMKeyDesiredConfigJSON],
		},
		SecretRefs: secretRefs,
	}, nil
}
