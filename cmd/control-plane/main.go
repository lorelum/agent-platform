// control-plane —— AgentPlatform 控制面服务入口：HTTP API（探针/认证/
// agents 与容器 API）+ paseo vhost 分发 + agent-runtime（TS 会话面）子进程
// 管理。生产形态 = 集群内单副本 Deployment（ADR 0008；manifest 归
// infra-gitops，ADR 0016）；模块划分见 docs/adr/0001-go-migration.md。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/lorelum/agent-platform/internal/config"
	httpsrv "github.com/lorelum/agent-platform/internal/http"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/lifecycle"
	"github.com/lorelum/agent-platform/internal/runtime"
	"github.com/lorelum/agent-platform/internal/session"
	"github.com/lorelum/agent-platform/internal/storage"
)

func main() {
	// --adopt-worker <id>：存量 worker 纳管登记（#91，一次执行退出）——
	// 读现网快照 → 归属校验 → owned Secret 读回 → DB（running + refs adopted）。
	adoptID := flag.String("adopt-worker", "", "存量 worker 纳管登记（container id；执行后退出）")
	flag.Parse()

	ctx := context.Background()

	// 1. config（env 加载；fail-closed：非法值启动即退出）
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	if *adoptID != "" {
		runAdopt(ctx, cfg, *adoptID)
		return
	}

	// 2. logger（slog，级别走 config）
	var level slog.Level
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if !cfg.K8sConfigured {
		logger.Warn("Kubernetes logs 配置未设置；container logs 路由将返回 503")
	}

	// 3. storage（SQLite + goose 迁移）
	store, err := storage.Open(ctx, cfg.DBPath)
	if err != nil {
		logger.Error("storage 打开失败", "err", err)
		os.Exit(1)
	}
	defer store.Close()
	logger.Info("storage 就绪", "path", cfg.DBPath)

	// 3b. 容器供给依赖；未配置 Kubernetes 时创建接口显式返回 503。
	var operator k8s.WorkerOperator
	var waiter interface {
		WaitReady(context.Context, k8s.ObjectRefs) error
	}
	var k8sClient *k8s.Client
	if cfg.K8sConfigured {
		client, err := k8s.NewClient(cfg.K8sAPIURL, k8s.ClientAuth{
			BearerToken:     cfg.K8sToken,
			BearerTokenFile: cfg.K8sTokenFile,
		}, cfg.K8sCAFile, cfg.K8sNamespace)
		if err != nil {
			logger.Error("Kubernetes client 初始化失败", "err", err)
			os.Exit(1)
		}
		k8sClient, operator, waiter = client, client, client
	}

	// 3c. runtime 通道装配（ADR 0005 / #88）：tcp 部署态 = 连接管理器 +
	// k8s TokenSource（owned Secret <cid>-ipc）+ 真实 registrar；stdio 开发态 =
	// 占位 registrar（Register 仅存在于 k8s 供给链）。tcp ⇒ K8sConfigured 由
	// config 双向禁则保证，k8sClient 在此非 nil。
	var ipcManager *runtime.Manager
	var mgrRegistrar *lifecycle.ManagerRegistrar
	registrar := lifecycle.NewUnavailableRuntimeRegistrar()
	if cfg.RuntimeTransport == "tcp" {
		tokenSrc, err := k8s.NewIPCTokenSource(k8sClient)
		if err != nil {
			logger.Error("ipc token source 初始化失败", "err", err)
			os.Exit(1)
		}
		ipcManager = runtime.NewManager(logger, tokenSrc)
		mgrRegistrar = lifecycle.NewManagerRegistrar(ipcManager, tokenSrc, cfg.K8sNamespace, cfg.RuntimeDialTemplate, logger)
		registrar = mgrRegistrar
	}
	creator := lifecycle.NewCreator(store, operator, waiter, registrar, cfg, logger)
	if mgrRegistrar != nil {
		// catalog pod 内热载（#174）：tcp 部署态装配 CatalogReloader；
		// stdio 开发态不装 = 激活链走全量重建（#111 原口径）
		creator.SetCatalogReloader(mgrRegistrar)
	}

	// #92：adopt CLI 与 server 是独立进程，DB 的 running 容器（含 adopted）
	// 启动时恢复到 Manager——尽力注册（单容器失败保持退避重连，不阻塞监听）。
	if cfg.RuntimeTransport == "tcp" {
		go lifecycle.RestoreRunning(ctx, store, registrar, cfg.K8sNamespace, logger)
	}

	// 4. TS runtime（会话面）——按传输形态装配（ADR 0005）：
	// stdio = 本地 spawn + 等 ready（开发态，会话走本地 handle，行为不变）；
	// tcp = 连接管理器按容器路由（部署态），事件经 containerID 标签分发。
	var sessMgr *session.Manager
	if cfg.RuntimeTransport == "tcp" {
		sessMgr = session.NewManager(nil, store, logger)
		sessMgr.SetRouter(ipcManager)
		ipcManager.OnEvent(sessMgr.HandleContainerEvent)
		logger.Info("runtime transport=tcp：连接管理器已装配（按容器路由会话调用）")
	} else {
		rt := runtime.New(logger)
		if err := rt.Start(ctx, cfg.NodePath, cfg.AgentRuntimeEntry, cfg.AgentRuntimeCwd); err != nil {
			logger.Error("agent-runtime 启动失败", "err", err)
			os.Exit(1)
		}
		readyCtx, cancelReady := context.WithTimeout(ctx, 10*time.Second)
		if err := rt.WaitReady(readyCtx); err != nil {
			logger.Error("agent-runtime 未就绪", "err", err)
			cancelReady()
			os.Exit(1)
		}
		cancelReady()
		logger.Info("agent-runtime 就绪")
		sessMgr = session.NewManager(rt, store, logger)
		// 5. session manager（编排会话，订阅本地 TS 事件；tcp 形态经 OnEvent 标签分发）
		sessMgr.Subscribe()
	}

	// 6. http server（探针 + 认证 + API）
	srv := httpsrv.NewServerWithCreator(cfg, store, sessMgr, logger, creator)
	if k8sClient != nil {
		// 上游名单拉取（#111）：同一 Client 读网关 Secret + 代理 GET /v1/models。
		srv.SetUpstreamFetcher(k8sClient)
	}
	if ipcManager != nil {
		mgr := ipcManager
		// 容器详情 runtime 一等字段：无句柄 → unregistered（tcp 态恒有该对象）
		srv.SetRuntimeSnapshotProvider(func(containerID string) (runtime.Snapshot, bool) {
			snap, _ := mgr.Snapshot(containerID)
			return snap, true
		})
		// 活动快照（#117）：详情 API 与 idle 评估器共用同一适配器
		activity := managerActivitySource{mgr: mgr}
		srv.SetActivityProvider(activity.ActivitySnapshot)
	}
	httpServer := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: srv.Handler(),
	}

	// paseo vhost 分发监听（#127 起）：按 Host 分发到 worker Service :6767。
	// 入口链路 = 集群私有内网 Traefik → worker-router Service → 此端口（ADR 0015）。
	// 独立端口独立 mux（与 API 鉴权面 fail-closed 分离）；监听地址已由 config
	// 层禁通配——此端口仅集群内可达。
	if cfg.PaseoExposureEnabled {
		vhostHandler, err := httpsrv.NewPaseoVhostHandler(httpsrv.PaseoVhost{
			DomainSuffix: cfg.PaseoDomainSuffix,
			Namespace:    cfg.K8sNamespace,
		})
		if err != nil {
			logger.Error("paseo vhost handler", "err", err)
			os.Exit(1)
		}
		vhostLn, err := net.Listen("tcp", cfg.PaseoVhostListen)
		if err != nil {
			logger.Error("bind paseo vhost listener", "addr", cfg.PaseoVhostListen, "err", err)
			os.Exit(1)
		}
		defer vhostLn.Close()
		vhostSrv := &http.Server{Handler: vhostHandler}
		go func() {
			if err := vhostSrv.Serve(vhostLn); err != nil && err != http.ErrServerClosed {
				logger.Error("paseo vhost server", "err", err)
			}
		}()
		logger.Info("paseo vhost listening", "addr", cfg.PaseoVhostListen, "domain", cfg.PaseoDomainSuffix)
	}

	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		logger.Error("bind control-plane listener", "addr", cfg.ListenAddr, "err", err)
		os.Exit(1)
	}
	defer listener.Close()

	// 7. listener 先绑定，reconcile 在后台执行，避免首轮 WaitReady 阻塞探针。
	if cfg.K8sConfigured {
		reconciler := lifecycle.NewReconciler(creator, logger)
		go func() {
			if err := reconciler.Run(ctx); err != nil {
				logger.Error("reconcile stopped", "err", err)
			}
		}()
		// idle 评估器（#117）：仅 tcp 部署态有活动源；stdio 形态不评估
		// （idle_policy 配置了也不生效，列表/详情照常展示）。
		if ipcManager != nil {
			idleEval := lifecycle.NewIdleEvaluator(creator, managerActivitySource{mgr: ipcManager}, logger)
			go func() {
				if err := idleEval.Run(ctx); err != nil {
					logger.Error("idle evaluator stopped", "err", err)
				}
			}()
		}
	}
	logger.Info("control-plane listening", "addr", cfg.ListenAddr)
	if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
		logger.Error("http server", "err", err)
		os.Exit(1)
	}
}

// managerActivitySource 适配 #117 两字段活动快照（lifecycle 不 import runtime）：
// channelState 取 IPC 通道状态（无句柄 = unregistered）；turns 取 agent/status
// 的 activeTurnCount——app-server 断连时其为 null（unknown），调用失败同样按
// unknown 处理（fail-closed：无法证明全闲即不判定全闲）。
type managerActivitySource struct {
	mgr *runtime.Manager
}

func (s managerActivitySource) ActivitySnapshot(ctx context.Context, containerID string) (lifecycle.ActivitySnapshot, error) {
	snap, ok := s.mgr.Snapshot(containerID)
	if !ok {
		return lifecycle.ActivitySnapshot{ChannelState: "unregistered"}, nil
	}
	var turns *int
	if raw, err := s.mgr.Call(ctx, containerID, "agent/status", nil); err == nil {
		var res struct {
			ActiveTurnCount *int `json:"activeTurnCount"`
		}
		if json.Unmarshal(raw, &res) == nil {
			turns = res.ActiveTurnCount
		}
	}
	return lifecycle.ActivitySnapshot{Turns: turns, ChannelState: string(snap.State)}, nil
}

// runAdopt 存量 worker 纳管登记 CLI 路径（#91）：复用 server 同源的 config /
// storage / k8s 装配，调 lifecycle.AdoptExisting 后退出。要求 Kubernetes 已
// 配置（Bearer token）；纯登记不占端口、不启动 reconciler。
func runAdopt(ctx context.Context, cfg *config.Config, containerID string) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if !cfg.K8sConfigured {
		logger.Error("adopt 需要 Kubernetes 配置（CONTROL_PLANE_K8S_*）")
		os.Exit(1)
	}
	store, err := storage.Open(ctx, cfg.DBPath)
	if err != nil {
		logger.Error("storage 打开失败", "err", err)
		os.Exit(1)
	}
	defer store.Close()
	client, err := k8s.NewClient(cfg.K8sAPIURL, k8s.ClientAuth{
		BearerToken:     cfg.K8sToken,
		BearerTokenFile: cfg.K8sTokenFile,
	}, cfg.K8sCAFile, cfg.K8sNamespace)
	if err != nil {
		logger.Error("Kubernetes client 初始化失败", "err", err)
		os.Exit(1)
	}
	if err := lifecycle.AdoptExisting(ctx, store, client, client, containerID, logger); err != nil {
		logger.Error("纳管失败", "container", containerID, "err", err)
		os.Exit(1)
	}
}
