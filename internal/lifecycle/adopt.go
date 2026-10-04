package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
)

// WorkerAdoptSource adopt 的集群侧信息来源（k8s.Client 实现）：
//   - InspectWorker：读现网 worker 对象快照反推 WorkerSpec（纳管的期望态
//     来源——不校验归属，校验归 operator.Adopt）；
//   - GetOrCreateIPCToken：owned IPC Secret 读回（#88 GetOrCreate 语义：
//     存在即读回复用不覆盖）。adopt 只验证可用性，token 值不经手落库。
//
// 两个能力在现实里恒为同一实现者（k8s.Client），合并为单接口——调用方
// 不再传三遍同一对象。
type WorkerAdoptSource interface {
	InspectWorker(ctx context.Context, containerID string) (k8s.WorkerSpec, error)
	GetOrCreateIPCToken(ctx context.Context, containerID string) (string, error)
}

// AdoptExisting 存量 worker 纳管登记（#91）：读现网快照反推期望态 →
// operator.Adopt 纯校验（五类对象存在 + 平台标签一致；**不打标**——对象带
// 标签由「先 apply 新模板」实现）→ owned Secret 读回 → DB 登记（running +
// refs complete、source=adopted）。纯登记：不修改任何集群对象、不写引用型
// Secret（PASEO_PASSWORD / CODEX_WS_TOKEN 原值沿用）。
func AdoptExisting(ctx context.Context, store *storage.Store, operator k8s.WorkerOperator, source WorkerAdoptSource, containerID string, logger *slog.Logger) error {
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
	// Precheck before any operator/token calls; CreateContainer repeats the check
	// in its write transaction to close the mapping-delete race.
	image, err := store.GetFrameworkImage(ctx, spec.Framework)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("framework %q image mapping unavailable: %w: %w", spec.Framework, storage.ErrFrameworkImageUnavailable, err)
		}
		return fmt.Errorf("load framework %q image mapping: %w", spec.Framework, err)
	}
	if spec.Image.Repository != image.Repository || spec.Image.Tag != image.Tag {
		logger.Warn("现网 worker 镜像与全局映射不一致；纳管后将按全局映射收敛", "container", containerID,
			"mapped_image", image.Repository+":"+image.Tag)
	}
	refs, err := operator.Adopt(ctx, spec)
	if err != nil {
		return fmt.Errorf("归属校验（对象须已带平台标签——apply 新模板实现）: %w", err)
	}
	// owned Secret 读回：验证存在 + 归属 + token 键有效（fail-closed：缺失/
	// 陌生/空值都会在此显式失败，而不是等 Pod 起不来或 hello 恒拒）。值丢弃。
	if _, err := source.GetOrCreateIPCToken(ctx, containerID); err != nil {
		return fmt.Errorf("owned ipc secret 读回: %w", err)
	}

	resourcesJSON, err := json.Marshal(storage.ResourceSpec{
		Requests: storage.ResourceValues{CPU: spec.Resources.Requests.CPU, Memory: spec.Resources.Requests.Memory},
		Limits:   storage.ResourceValues{CPU: spec.Resources.Limits.CPU, Memory: spec.Resources.Limits.Memory},
	})
	if err != nil {
		return fmt.Errorf("marshal resources: %w", err)
	}
	storageRefs := storageRefsFromK8s(refs, true)
	storageRefs.Source = "adopted"
	refsJSON, err := json.Marshal(storageRefs)
	if err != nil {
		return fmt.Errorf("marshal refs: %w", err)
	}
	container := &storage.Container{
		ID: containerID, Name: spec.Name, Framework: spec.Framework, Status: "running",
		ConfigJSON:    spec.Config.DesiredConfigJSON,
		ResourcesJSON: string(resourcesJSON),
		K8sRefsJSON:   string(refsJSON),
	}
	if err := store.CreateContainer(ctx, container); err != nil {
		return fmt.Errorf("登记容器: %w", err)
	}
	logger.Info("存量 worker 已纳管", "container", containerID, "deployment", refs.Deployment, "source", "adopted")
	return nil
}
