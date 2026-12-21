package k8s

import (
	"context"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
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
	depLayout := dep.Annotations[AnnotationStorageLayoutVersion]
	if err := environment.ValidateStorageLayoutVersion(depLayout); err != nil {
		return environment.WorkerSpec{}, err
	}
	ctn := dep.Spec.Template.Spec.Containers[0]
	manifest := c.agentManifest()
	claims, err := validateLiveDeploymentStorageLayout(manifest, dep, depLayout, false)
	if err != nil {
		return environment.WorkerSpec{}, err
	}
	refs := environment.ObjectRefs{
		Namespace:            c.namespace,
		ContainerID:          containerID,
		Deployment:           dep.Name,
		VolumeClaims:         claims,
		Secret:               environment.IPCSecretName(containerID),
		StorageLayoutVersion: depLayout,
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
	var bridge *environment.BridgeWorker
	if depLayout == environment.StorageLayoutV2 {
		if err := validatePaseoIdentityMount(dep, containerID); err != nil {
			return environment.WorkerSpec{}, err
		}
		bridge, err = extractBridgeWorker(dep)
		if err != nil {
			return environment.WorkerSpec{}, err
		}
		if err := verifyBridgeDeploymentTopology(dep, &services.Items[0], containerID, bridge, false); err != nil {
			return environment.WorkerSpec{}, err
		}
	}
	agentImages := make(map[string]environment.ImageSpec)
	observedAgents := make(map[string]bool)
	for _, agent := range manifest.Agents() {
		if agent.StateVolume != nil {
			if _, hasRole := refs.VolumeClaims[agent.StateVolume.Role]; hasRole {
				observedAgents[agent.ID] = true
			}
		}
	}
	pod := dep.Spec.Template.Spec
	for _, init := range pod.InitContainers {
		if agent, ok := manifest.LookupByInitContainer(init.Name); ok {
			observedAgents[agent.ID] = true
			if !agent.AllowAdopt {
				continue
			}
			if _, duplicate := agentImages[agent.ID]; duplicate || init.Image == "" || !validProgramCopy(pod, agent.Delivery, init) {
				return environment.WorkerSpec{}, fmt.Errorf("%w: incomplete or conflicting %s asset copy", environment.ErrIncomplete, agent.ID)
			}
			agentImages[agent.ID] = splitImage(init.Image)
		}
	}
	for _, volume := range pod.Volumes {
		agent, ok := manifest.LookupByProgramVolume(volume.Name)
		if !ok {
			continue
		}
		observedAgents[agent.ID] = true
		if !agent.AllowAdopt {
			continue
		}
		_, matched := agentImages[agent.ID]
		if volume.EmptyDir != nil && matched && volume.Image == nil {
			continue
		}
		if matched || volume.Image == nil || volume.Image.Reference == "" || agent.Delivery.Mode != residentagents.DeliveryImageVolume || !hasAgentImageMount(ctn.VolumeMounts, agent) {
			return environment.WorkerSpec{}, fmt.Errorf("%w: incomplete or conflicting %s program volume", environment.ErrIncomplete, agent.ID)
		}
		agentImages[agent.ID] = splitImage(volume.Image.Reference)
	}
	for _, agent := range manifest.Agents() {
		if observedAgents[agent.ID] && !agent.AllowAdopt {
			// Live projections cannot prove the accepted masked snapshot/profile/version.
			// Do not turn a multi-agent worker into a partial fixed target.
			return environment.WorkerSpec{}, fmt.Errorf("%w: %s adoption requires its original persisted configuration snapshot; restore the control-plane database", environment.ErrIncomplete, agent.DisplayName)
		}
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
	workerTerminalVersion := dep.Spec.Template.Labels["agentplatform.io/worker-terminal"]
	if workerTerminalVersion == "v1" {
		workerTerminalVersion = "1"
	}
	return environment.WorkerSpec{
		ContainerID:                 containerID,
		Name:                        name,
		Framework:                   dep.Labels[LabelFramework],
		Namespace:                   c.namespace,
		Image:                       environment.ImageSpec{Repository: repository, Tag: tag},
		AgentImages:                 agentImages,
		Bridge:                      bridge,
		ExistingRefs:                &refs,
		WorkerContent:               refs.VolumeClaims["worker-content"] != "",
		StorageLayoutVersion:        depLayout,
		GHVersion:                   dep.Spec.Template.Annotations["agentplatform.io/gh-version"],
		MCPVersion:                  dep.Spec.Template.Annotations["agentplatform.io/mcp-version"],
		LarkVersion:                 dep.Spec.Template.Annotations["agentplatform.io/lark-version"],
		PluginInstallVersion:        dep.Spec.Template.Annotations["agentplatform.io/plugin-install-version"],
		WorkerTerminalVersion:       workerTerminalVersion,
		WorkerSkillsVersion:         dep.Spec.Template.Annotations["agentplatform.io/worker-skills-version"],
		OMPCustomImageVolumeVersion: dep.Spec.Template.Annotations["agentplatform.io/omp-custom-image-volume-version"],
		Replicas:                    dep.Spec.Replicas,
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
