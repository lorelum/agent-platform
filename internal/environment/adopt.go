package environment

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/lorelum/agent-platform/internal/native/codex"

	"github.com/lorelum/agent-platform/internal/native/paseo"
)

// WorkerAdoptSource adopt 的集群侧信息来源（k8s.Client 实现）：
//   - InspectWorker：读现网 worker 对象快照反推 WorkerSpec（纳管的期望态
//     来源——不校验归属，校验归 operator.Adopt）；
//   - GetIPCToken：仅在 running 的拆分实例纳管时只读验证 owned IPC Secret，
//     不创建或覆盖认证材料。旧事实采集不要求 released 已撤销的 token。
//
// 两个能力在现实里恒为同一实现者（k8s.Client），合并为单接口——调用方
// 不再传三遍同一对象。
type WorkerAdoptSource interface {
	InspectWorker(ctx context.Context, containerID string) (WorkerSpec, error)
	GetIPCToken(ctx context.Context, containerID string) (string, error)
}

// AdoptExisting validates and registers retained worker facts without changing
// cluster objects or credentials. Registration remains pending explicit owner
// and accepted-catalog mapping; it does not restore business access or reconcile.
func AdoptExisting(ctx context.Context, store AdoptStore, operator WorkerOperator, source WorkerAdoptSource, containerID string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	if _, err := store.GetContainer(ctx, containerID); err == nil {
		return fmt.Errorf("容器 %s 已登记（adopt 仅纳管未登记的存量对象；如需重置先 Release）", containerID)
	}
	spec, err := source.InspectWorker(ctx, containerID)
	if err != nil {
		return fmt.Errorf("读取现网快照: %w", err)
	}
	if spec.Config.MCPDigest != "" {
		return fmt.Errorf("accepted MCP inputs require the original platform registration; cannot infer them from live files: %w", ErrIncomplete)
	}
	var legacy *ResidentFacts
	if len(spec.AgentImages) == 0 {
		factsSource, ok := source.(residentFactSource)
		if !ok {
			return fmt.Errorf("verified legacy fact collection unavailable: %w", ErrIncomplete)
		}
		if spec.ExistingRefs == nil {
			return fmt.Errorf("verified resource roles unavailable: %w", ErrIncomplete)
		}
		released := spec.Replicas != nil && *spec.Replicas == 0
		facts, err := factsSource.CollectResidentFacts(ctx, containerID, *spec.ExistingRefs, released, nil)
		if err != nil {
			return err
		}
		spec.ExistingRefs = &facts.Refs
		legacy = &ResidentFacts{Image: facts.Image, Evidence: facts.Evidence}
	}
	var refs ObjectRefs
	if legacy != nil {
		refs = *spec.ExistingRefs
	} else {
		if err := codex.ValidateCatalogJSON(spec.Config.ModelCatalogJSON); err != nil {
			return fmt.Errorf("validate adopted Codex catalog: %w", err)
		}
		if err := paseo.ValidateConfigJSON(spec.Config.PaseoConfigJSON); err != nil {
			return fmt.Errorf("validate adopted Paseo config: %w", err)
		}
		refs, err = operator.Adopt(ctx, spec)
		if err != nil {
			return fmt.Errorf("validate adopted resources: %w", err)
		}
	}
	status := "running"
	if spec.Replicas != nil && *spec.Replicas == 0 {
		status = "released"
	}
	if legacy == nil && status == "running" {
		if _, err := source.GetIPCToken(ctx, containerID); err != nil {
			return fmt.Errorf("read owned IPC Secret: %w", err)
		}
	}

	resourcesJSON, err := json.Marshal(ResourceSpec{
		Requests: ResourceValues{CPU: spec.Resources.Requests.CPU, Memory: spec.Resources.Requests.Memory},
		Limits:   ResourceValues{CPU: spec.Resources.Limits.CPU, Memory: spec.Resources.Limits.Memory},
	})
	if err != nil {
		return fmt.Errorf("marshal resources: %w", err)
	}
	storageRefs := storageRefsFromK8s(refs, true)
	storageRefs.Source = "adopted"
	storageRefs.LegacyFacts = legacy
	if legacy == nil {
		agents := make(map[string]ResidentImage, len(spec.AgentImages))
		for agent, image := range spec.AgentImages {
			agents[agent] = ResidentImage{Repository: image.Repository, Tag: image.Tag}
		}
		storageRefs.Combination = &ResidentCombination{Base: ResidentImage{Repository: spec.Image.Repository, Tag: spec.Image.Tag}, Agents: agents, GHVersion: spec.GHVersion, MCPVersion: spec.MCPVersion, LarkVersion: spec.LarkVersion}
	}
	refsJSON, err := json.Marshal(storageRefs)
	if err != nil {
		return fmt.Errorf("marshal refs: %w", err)
	}
	container := &Container{
		ID: containerID, Name: spec.Name, Framework: spec.Framework, Status: status,
		ConfigJSON:    spec.Config.DesiredConfigJSON,
		ResourcesJSON: string(resourcesJSON),
		K8sRefsJSON:   string(refsJSON),
	}
	if err := store.RegisterEnvironment(ctx, container); err != nil {
		return fmt.Errorf("登记容器: %w", err)
	}
	logger.Warn("存量 worker 已登记，待资源映射；尚未恢复业务访问和对拍", "container", containerID, "deployment", refs.Deployment, "source", "adopted", "next", "恢复稳定账号，核验原 ConfigMap catalog，再执行 resources-inventory / resources-migrate")
	return nil
}
