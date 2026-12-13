package pod

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/execution/protocol"
)

// Procs 抽象“任务 UID 的存活进程”的枚举与终止。
type Procs interface {
	// UIDPIDs 返回 uid 名下存活（非僵尸）进程的 PID，升序，不含调用进程自身。
	// 读取失败返回错误（collect 因此 fail-closed）。
	UIDPIDs(uid uint32) ([]int, error)
	// Kill 向 pid 发 SIGKILL；进程已不存在不算错误。
	Kill(pid int) error
}

// Collector 是普通容器 `collector`：停止任务 UID 的全部进程，收集声明目录，
// 提供 bundle，直到 CP 调用 /done。以 UID 0 + 仅 KILL/DAC_OVERRIDE 运行（ADR 0020）。
type Collector struct {
	cfg   CollectorConfig
	procs Procs
	log   *slog.Logger
	root  *os.Root

	// 测试可调。
	killRounds   int
	killInterval time.Duration
	hooks        collectHooks

	mu     sync.Mutex // 串行化 collect/bundle，并发或重试的 collect 不会交错覆盖 bundle
	bundle []byte

	done     chan struct{}
	doneOnce sync.Once
}

// NewCollector 校验配置、打开 root。非 Linux 平台拒绝（缺 O_NOFOLLOW 等原语）。
func NewCollector(cfg CollectorConfig, procs Procs, log *slog.Logger) (*Collector, error) {
	if !platformSupported {
		return nil, errors.New("collector is only supported on linux")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("open root %s: %w", cfg.Root, err)
	}
	return &Collector{
		cfg: cfg, procs: procs, log: log, root: root,
		killRounds: 50, killInterval: 100 * time.Millisecond,
		done: make(chan struct{}),
	}, nil
}

// Close 释放 root 句柄。
func (c *Collector) Close() error { return c.root.Close() }

// Server 返回签名 HTTP 入口。
func (c *Collector) Server() *protocol.Server {
	route := func(h func() protocol.Result) protocol.Route {
		return protocol.Route{MaxBody: 1 << 10, Handle: func(*http.Request, []byte) protocol.Result { return h() }}
	}
	return &protocol.Server{Key: c.cfg.Key, Routes: map[string]protocol.Route{
		protocol.PathStop:    route(c.handleStop),
		protocol.PathCollect: route(c.handleCollect),
		protocol.PathBundle:  route(c.handleBundle),
		protocol.PathDone:    route(c.handleDone),
	}}
}

// Serve 在 ln 上服务，直到 CP 调用 /done（返回 nil）或 ctx 取消。
func (c *Collector) Serve(ctx context.Context, ln net.Listener) error {
	return serveUntil(ctx, c.Server(), ln, c.done)
}

func internalErr(err error) protocol.Result {
	return protocol.ErrResult(http.StatusInternalServerError, protocol.CodeInternal, err.Error(), nil)
}

// handleStop 对任务 UID 全部进程循环 SIGKILL，直到枚举为空或轮次耗尽。不受 409 限制。
func (c *Collector) handleStop() protocol.Result {
	resp := protocol.StopResponse{Remaining: []int{}}
	for range c.killRounds {
		pids, err := c.procs.UIDPIDs(c.cfg.TaskUID)
		if err != nil {
			return internalErr(err)
		}
		if len(pids) == 0 {
			return protocol.JSONResult(http.StatusOK, resp)
		}
		for _, pid := range pids {
			if err := c.procs.Kill(pid); err != nil {
				if len(resp.Errors) < 5 { // 非 root 时每轮每进程都会 EPERM，只留前几条
					resp.Errors = append(resp.Errors, fmt.Sprintf("kill %d: %v", pid, err))
				}
				continue
			}
			resp.Killed++
		}
		time.Sleep(c.killInterval)
	}
	rem, err := c.procs.UIDPIDs(c.cfg.TaskUID)
	if err != nil {
		return internalErr(err)
	}
	if rem != nil {
		resp.Remaining = rem
	}
	c.log.Warn("stop: processes remain after kill rounds", "killed", resp.Killed, "remaining", len(rem))
	return protocol.JSONResult(http.StatusOK, resp)
}

// handleCollect：任务 UID 仍有存活进程 → 409；否则收集，违规 → 422。
func (c *Collector) handleCollect() protocol.Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	// 任何一次 collect 都先作废上一次的 bundle：失败（409/422）后 /bundle 必须是 409，不能返回旧产物。
	c.bundle = nil

	pids, err := c.procs.UIDPIDs(c.cfg.TaskUID)
	if err != nil {
		return internalErr(err)
	}
	if len(pids) > 0 {
		return protocol.ErrResult(http.StatusConflict, protocol.CodeProcessesAlive, "task processes still alive",
			map[string]any{"pids": pids})
	}

	res, err := collectBundle(c.root, c.cfg.Dirs, c.cfg.Exclude, c.cfg.Limits, c.hooks)
	if err != nil {
		var rej *RejectError
		if errors.As(err, &rej) {
			c.log.Warn("collect rejected", "code", rej.Code, "path", rej.Path, "msg", rej.Msg)
			return rej.result()
		}
		c.log.Error("collect failed", "err", err)
		return internalErr(err)
	}

	sha := protocol.BodyHash(res.bundle)
	response := protocol.JSONResult(http.StatusOK, protocol.CollectResponse{Files: res.files, BundleSHA256: sha, BundleBytes: int64(len(res.bundle))})
	if len(response.Body) > protocol.MaxControlResponseBytes {
		return protocol.ErrResult(http.StatusUnprocessableEntity, protocol.CodeManifestTooLarge, "manifest exceeds control response limit", nil)
	}
	c.bundle = res.bundle
	// 诊断（#234 未闭合的 bundleVerified=false）：期望摘要与实际字节数。
	c.log.Info("collect ok", "files", len(res.files), "bundle_sha256", sha, "bundle_bytes", len(res.bundle))
	return response
}

// handleBundle 返回最近一次成功 collect 的 bundle。
func (c *Collector) handleBundle() protocol.Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bundle == nil {
		return protocol.ErrResult(http.StatusConflict, protocol.CodeBundleNotReady, "no successful collect yet", nil)
	}
	c.log.Info("bundle served", "bundle_sha256", protocol.BodyHash(c.bundle), "bundle_bytes", len(c.bundle))
	return protocol.Result{Status: http.StatusOK, Body: c.bundle}
}

func (c *Collector) handleDone() protocol.Result {
	c.doneOnce.Do(func() { close(c.done) })
	return protocol.JSONResult(http.StatusOK, map[string]string{"status": "bye"})
}
