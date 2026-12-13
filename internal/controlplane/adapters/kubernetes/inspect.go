package k8s

import (
	"context"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// InspectWorker 读现网 worker 对象快照反推 environment.WorkerSpec（adopt 纳管用，#91）。
// 纯读：不校验归属标签（那是 Adopt 的职责）、不修改任何对象。镜像必须是
// 共享发布 tag 形态（repo:baseline-vX.Y）——其他形态会在后续 Adopt 的
// 渲染校验中被拒。
func (c *Client) InspectWorker(ctx context.Context, containerID string) (environment.WorkerSpec, error) {
	if containerID == "" {
		return environment.WorkerSpec{}, fmt.Errorf("%w: inspect 缺少 container id", environment.ErrInvalidSpec)
	}
	dep, err := c.clientset.AppsV1().Deployments(c.namespace).Get(ctx, containerID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return environment.WorkerSpec{}, fmt.Errorf("%w: deployment %s", environment.ErrObjectNotFound, containerID)
	}
	if err != nil {
		return environment.WorkerSpec{}, fmt.Errorf("get deployment %s: %w", containerID, err)
	}
	if len(dep.Spec.Template.Spec.Containers) == 0 {
		return environment.WorkerSpec{}, fmt.Errorf("%w: deployment %s 无容器定义", environment.ErrInvalidSpec, containerID)
	}
	ctn := dep.Spec.Template.Spec.Containers[0]
	refs := environment.ObjectRefs{Namespace: c.namespace, ContainerID: containerID, Deployment: dep.Name, VolumeClaims: volumeClaims(dep.Spec.Template.Spec.Volumes), Secret: environment.IPCSecretName(containerID)}
	refs.VolumeClaims, err = residentVolumeClaims(dep.Spec.Template.Spec)
	if err != nil {
		return environment.WorkerSpec{}, err
	}
	for _, volume := range dep.Spec.Template.Spec.Volumes {
		if volume.Name == "lark-app" && volume.Secret != nil {
			return environment.WorkerSpec{}, fmt.Errorf("%w: Lark selection requires restoring the original control-plane database", environment.ErrIncomplete)
		}
		if volume.Name == "github-auth" && volume.Secret != nil {
			return environment.WorkerSpec{}, fmt.Errorf("%w: GitHub authorization adoption requires the original persisted configuration selection; restore the control-plane database", environment.ErrIncomplete)
		}
		if volume.ConfigMap != nil {
			refs.ConfigMap = volume.ConfigMap.Name
		}
		if volume.Name == paseoIdentityVolume && volume.Secret != nil {
			refs.IdentitySecret = volume.Secret.SecretName
		}
	}
	services, err := c.clientset.CoreV1().Services(c.namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelWorker + "=" + dep.Name})
	if err != nil {
		return environment.WorkerSpec{}, fmt.Errorf("inspect service: %w", err)
	}
	if len(services.Items) != 1 {
		return environment.WorkerSpec{}, fmt.Errorf("%w: unique service reference required", environment.ErrIncomplete)
	}
	refs.Service = services.Items[0].Name
	agentImages := make(map[string]environment.ImageSpec)
	_, hasOMP := refs.VolumeClaims["omp-state"]
	for _, init := range dep.Spec.Template.Spec.InitContainers {
		if init.Name == "codex-assets" {
			agentImages["codex"] = splitImage(init.Image)
		}
		if init.Name == ompAssetContainer {
			hasOMP = true
		}
	}
	if hasOMP || ompAssetImageVolume(dep.Spec.Template.Spec) != nil {
		// Live projections cannot prove the accepted masked snapshot/profile/version.
		// Do not turn a dual-agent worker into a Codex-only fixed target.
		return environment.WorkerSpec{}, fmt.Errorf("%w: OMP adoption requires its original persisted configuration snapshot; restore the control-plane database", environment.ErrIncomplete)
	}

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
	var secretRefs []environment.SecretRef
	for _, env := range ctn.Env {
		if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
			continue
		}
		secretRefs = append(secretRefs, environment.SecretRef{
			EnvVar:     env.Name,
			SecretName: env.ValueFrom.SecretKeyRef.Name,
			Key:        env.ValueFrom.SecretKeyRef.Key,
		})
	}

	cm, err := c.clientset.CoreV1().ConfigMaps(c.namespace).Get(ctx, refs.ConfigMap, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return environment.WorkerSpec{}, fmt.Errorf("%w: configmap %s", environment.ErrObjectNotFound, configMapName(containerID))
	}
	if err != nil {
		return environment.WorkerSpec{}, fmt.Errorf("get configmap %s: %w", configMapName(containerID), err)
	}

	name := dep.Annotations[AnnotationDisplayName]
	if name == "" {
		name = containerID
	}
	return environment.WorkerSpec{
		ContainerID:           containerID,
		Name:                  name,
		Framework:             dep.Labels[LabelFramework],
		Namespace:             c.namespace,
		Image:                 environment.ImageSpec{Repository: repository, Tag: tag},
		AgentImages:           agentImages,
		ExistingRefs:          &refs,
		WorkerContent:         refs.VolumeClaims["worker-content"] != "",
		GHVersion:             dep.Spec.Template.Annotations["agentplatform.io/gh-version"],
		MCPVersion:            dep.Spec.Template.Annotations["agentplatform.io/mcp-version"],
		LarkVersion:           dep.Spec.Template.Annotations["agentplatform.io/lark-version"],
		PluginInstallVersion:  dep.Spec.Template.Annotations["agentplatform.io/plugin-install-version"],
		WorkerTerminalVersion:       dep.Spec.Template.Labels["agentplatform.io/worker-terminal"],
		WorkerSkillsVersion:         dep.Spec.Template.Annotations["agentplatform.io/worker-skills-version"],
		OMPCustomImageVolumeVersion: dep.Spec.Template.Annotations["agentplatform.io/omp-custom-image-volume-version"],
		Replicas:              dep.Spec.Replicas,
		Resources: environment.ResourceSpec{
			Requests: environment.ResourceValues{CPU: ctn.Resources.Requests.Cpu().String(), Memory: ctn.Resources.Requests.Memory().String()},
			Limits:   environment.ResourceValues{CPU: ctn.Resources.Limits.Cpu().String(), Memory: ctn.Resources.Limits.Memory().String()},
		},
		Config: environment.ConfigProjection{
			ConfigTOML:        cm.Data[CMKeyConfigTOML],
			ModelCatalogJSON:  cm.Data[CMKeyModelCatalogJSON],
			PaseoConfigJSON:   cm.Data[CMKeyPaseoConfigJSON],
			DesiredConfigJSON: cm.Data[CMKeyDesiredConfigJSON],
			MCPDigest:         cm.Data["mcp-digest"],
		},
		SecretRefs: secretRefs,
	}, nil
}
