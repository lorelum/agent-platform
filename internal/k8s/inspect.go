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
// 共享发布 tag 形态（repo:baseline-vX.Y）——其他形态会在后续 Adopt 的
// 渲染校验中被拒。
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

	// 镜像拆分 repo:tag（tag 载体 = 最后一个 '/' 之后的 ':'——registry 的
	// host:port 在 '/' 之前不受影响）。无 ':' = latest 形态 Tag 留空；旧
	// digest pin 形态会拆出非发布 tag——两者都交渲染入口校验拒绝（Image
	// 字段不落库，adopt 只做归属校验，无扩散面）。
	repository, tag := ctn.Image, ""
	tail := ctn.Image
	if slash := strings.LastIndex(ctn.Image, "/"); slash >= 0 {
		tail = ctn.Image[slash+1:]
	}
	if colon := strings.LastIndex(tail, ":"); colon >= 0 {
		repository, tag = ctn.Image[:len(ctn.Image)-len(tail)+colon], tail[colon+1:]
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

	cm, err := c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, configMapName(containerID), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return WorkerSpec{}, fmt.Errorf("%w: configmap %s", ErrObjectNotFound, configMapName(containerID))
	}
	if err != nil {
		return WorkerSpec{}, fmt.Errorf("get configmap %s: %w", configMapName(containerID), err)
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
		Image:       ImageSpec{Repository: repository, Tag: tag},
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
