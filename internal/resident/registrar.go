package resident

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/lorelum/agent-platform/internal/agents/codex"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/workerops"
)

// ipcPort worker Service 的 IPC 端口（ADR 0005：4600 随监听者加入）。
const ipcPort = 4600

// DefaultRuntimeDialTemplate 默认拨号地址（集群内 FQDN）。集群内控制面
// （#132 常驻化）零配置直用；host 形态（回滚包）经 env 覆盖（#91 桥接保留）。
const DefaultRuntimeDialTemplate = "{{service}}.{{namespace}}.svc.cluster.local:{{port}}"

// formatDialAddr 应用拨号模板：占位符 {{service}}/{{namespace}}/{{port}}；
// 模板为空用默认。字面地址（无占位符）合法——单存量 worker 的 host 形态场景。
func formatDialAddr(tmpl, service, namespace string, port int) string {
	if tmpl == "" {
		tmpl = DefaultRuntimeDialTemplate
	}
	return strings.NewReplacer(
		"{{service}}", service,
		"{{namespace}}", namespace,
		"{{port}}", strconv.Itoa(port),
	).Replace(tmpl)
}

// ManagerRegistrar 是 RuntimeRegistrar 的真实现（#88）：经 workerops.Manager
// 注册/注销容器通道。桥接层放本包（环境级 owner，04 §5.1 两级协调）——
// k8s.ObjectRefs → 拨号地址的翻译需要 k8s 类型，而 runtime 包不 import k8s。
type ManagerRegistrar struct {
	manager      *workerops.Manager
	tokens       workerops.TokenSource
	namespace    string
	dialTemplate string
	logger       *slog.Logger
}

// NewManagerRegistrar 创建 registrar（main 装配：Manager + k8s TokenSource；
// dialTemplate 来自 config.RuntimeDialTemplate，空 = 集群内 FQDN 默认）。
func NewManagerRegistrar(manager *workerops.Manager, tokens workerops.TokenSource, namespace, dialTemplate string, logger *slog.Logger) *ManagerRegistrar {
	if logger == nil {
		logger = slog.Default()
	}
	return &ManagerRegistrar{manager: manager, tokens: tokens, namespace: namespace, dialTemplate: dialTemplate, logger: logger}
}

// Register 注册通道并等待一次完整握手（dial + hello，#87 语义：hello-ok 即注册）。
func (r *ManagerRegistrar) Register(ctx context.Context, containerID string, refs k8s.ObjectRefs) error {
	if err := r.manager.Register(ctx, containerID, r.dialAddr(refs)); err != nil {
		return fmt.Errorf("%w: %v", ErrRuntimeUnavailable, err)
	}
	return nil
}

// Attach 只登记连接意图：handle 缺失即启动后台连接，不等待健康。
func (r *ManagerRegistrar) Attach(containerID string, refs k8s.ObjectRefs) (bool, error) {
	return r.manager.Attach(containerID, r.dialAddr(refs)), nil
}

func (r *ManagerRegistrar) dialAddr(refs k8s.ObjectRefs) string {
	ns := refs.Namespace
	if ns == "" {
		ns = r.namespace
	}
	return formatDialAddr(r.dialTemplate, refs.Service, ns, ipcPort)
}

// Unregister 注销通道并清理 owned ipc Secret（与引用型共享 Secret 的保留语义
// 区分，ADR 0005 决策 4）。Secret 清理失败显式上抛——Release 不标记
// released，重复 DELETE 可重试清理（review #90 F1：吞错会让含凭据的 Secret
// 永久遗留——released 容器被幂等早退跳过，孤儿扫描也只覆盖行已删的场景）。
func (r *ManagerRegistrar) Unregister(ctx context.Context, containerID string) error {
	if err := r.manager.Unregister(ctx, containerID); err != nil {
		return err
	}
	if err := r.tokens.Delete(ctx, containerID); err != nil {
		return fmt.Errorf("清理 owned ipc secret: %w", err)
	}
	return nil
}

// ReloadCatalog requires the Paseo-specific confirmation method. Old workers fail closed.
func (r *ManagerRegistrar) ReloadCatalog(ctx context.Context, containerID, catalogSHA256 string) (bool, error) {
	raw, err := r.manager.Call(ctx, containerID, "agent/apply-codex-catalog", map[string]any{"catalogSHA256": catalogSHA256})
	if err != nil {
		return false, fmt.Errorf("ipc reload-catalog: %w", err)
	}
	return codex.DecodeCatalogActivation(raw, catalogSHA256)
}
