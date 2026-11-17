// control-plane wires domain use cases and technical adapters. Production uses
// authenticated worker TCP IPC; the TS subprocess is local stdio development only.
package main

import (
	"context"
	"flag"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lorelum/agent-platform/internal/accounts"
	"github.com/lorelum/agent-platform/internal/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/adapters/github"
	httpsrv "github.com/lorelum/agent-platform/internal/adapters/httpapi"
	"github.com/lorelum/agent-platform/internal/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/adapters/registry"
	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane"
	residentenv "github.com/lorelum/agent-platform/internal/environment"
	"github.com/lorelum/agent-platform/internal/execution/environment"
	execservice "github.com/lorelum/agent-platform/internal/execution/service"
	"github.com/lorelum/agent-platform/internal/native/codex"
	"github.com/lorelum/agent-platform/internal/native/omp"
	"github.com/lorelum/agent-platform/internal/settings"
)

func main() {
	if handled, err := runOwnershipCommand(context.Background(), os.Args[1:], os.Stdout); handled {
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	if handled, code := runExecPodCommand(os.Args[1:]); handled {
		os.Exit(code)
	}
	if handled, err := runAccountCommand(context.Background(), os.Args[1:], os.Stdin, os.Stdout); handled {
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	// --adopt-worker <id>：存量 worker 纳管登记（#91，一次执行退出）——
	// 读现网快照 → 归属校验 → owned Secret 读回 → DB（running + refs adopted）。
	adoptID := flag.String("adopt-worker", "", "存量 worker 纳管登记（container id；执行后退出）")
	imageOptions := registerWorkerImageFlags(flag.CommandLine)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if imageOptions.requested() {
		if *adoptID != "" {
			log.Fatal("worker image configuration and adopt-worker are mutually exclusive")
		}
		if err := configureWorkerImage(ctx, imageOptions, os.Stdout); err != nil {
			log.Fatalf("configure worker image: %v", err)
		}
		return
	}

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
	store, err := sqlite.Open(ctx, cfg.DBPath)
	if err != nil {
		logger.Error("storage 打开失败", "err", err)
		os.Exit(1)
	}
	defer store.Close()
	logger.Info("storage 就绪", "path", cfg.DBPath)
	accountService, err := accounts.New(store)
	if err != nil {
		log.Fatalf("accounts: %v", err)
	}
	if cfg.K8sConfigured {
		if err := validateWorkerImages(ctx, store); err != nil {
			logger.Error("worker image configuration invalid; initialize DB before starting", "err", err)
			os.Exit(1)
		}
	}

	// 3b. 容器供给依赖；未配置 Kubernetes 时创建接口显式返回 503。
	var operator residentenv.WorkerOperator
	var waiter residentenv.ReadyWaiter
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
	var ipcManager *workerops.Manager
	var mgrRegistrar *workerops.ManagerRegistrar
	registrar := residentenv.NewUnavailableRuntimeRegistrar()
	if cfg.RuntimeTransport == "tcp" {
		tokenSrc, err := k8s.NewIPCTokenSource(k8sClient)
		if err != nil {
			logger.Error("ipc token source 初始化失败", "err", err)
			os.Exit(1)
		}
		ipcManager = workerops.NewManager(logger, tokenSrc)
		mgrRegistrar = workerops.NewManagerRegistrar(ipcManager, tokenSrc, cfg.K8sNamespace, cfg.RuntimeDialTemplate, logger)
		registrar = mgrRegistrar
	}
	var ompSecrets omp.SecretStore
	if k8sClient != nil {
		secrets, err := k8s.NewOMPSecrets(k8sClient)
		if err != nil {
			logger.Error("OMP credential store 初始化失败", "err", err)
			os.Exit(1)
		}
		ompSecrets = secrets
	}
	ompService := agentconfig.New(store, ompSecrets)
	var githubSecrets connections.Secrets
	if k8sClient != nil {
		githubSecrets = k8s.NewGitHubSecrets(k8sClient)
	}
	githubService := connections.New(store, githubSecrets, github.NewAccountChecker())
	if k8sClient != nil {
		login, err := github.NewLogin(ctx)
		if err != nil {
			logger.Error("GitHub native authorization unavailable", "err", err)
			os.Exit(1)
		}
		if err := githubService.EnableAuthorization(ctx, login); err != nil {
			logger.Error("GitHub credential cutover failed", "err", err)
			os.Exit(1)
		}
	}
	defer githubService.Close()
	lifecycle := residentenv.NewService(store, operator, waiter, registrar, cfg, logger)
	var catalogReloader agentconfig.CatalogReloader
	var ompReloader agentconfig.OMPConfigReloader
	if ipcManager != nil {
		catalogReloader = codex.NewCatalogReloader(ipcManager)
		ompReloader = omp.NewConfigReloader(ipcManager)
	}
	configApp := agentconfig.NewApplication(store, ompService, lifecycle, catalogReloader, ompReloader)
	codexService := agentconfig.NewCodexService(store)
	creator := controlplane.NewCreator(store, lifecycle, configApp, cfg.MaxContainers)
	if cfg.ReleaseTokenFile != "" {
		releases, err := github.NewResidentReleases(cfg.ReleaseTokenFile)
		if err != nil {
			logger.Error("release source configuration invalid", "err", err)
			os.Exit(1)
		}
		creator.SetResidentReleaseSource(releases.Resolve)
	}
	creator.SetOMPConfigService(ompService)
	creator.SetGitHubConfigService(githubService)
	creator.SetPaseoProjection(cfg.PaseoExposureEnabled, cfg.PaseoDomainSuffix)
	var skillsRuntime skills.SkillsRuntime
	var instructionsRuntime instructions.Runtime
	if ipcManager != nil {
		skillsRuntime, instructionsRuntime = ipcManager, ipcManager
	}
	facts := controlplane.ContentFacts{Environment: lifecycle}
	skillsApp := skills.NewApplication(store, skillsRuntime, facts, lifecycle, logger)
	instructionsApp := instructions.NewApplication(store, instructionsRuntime, facts, lifecycle, logger)
	creator.SetSkillsApplication(skillsApp)
	creator.SetInstructionsApplication(instructionsApp)
	var mcpSecrets mcp.Secrets
	var mcpRuntime mcp.Runtime
	if k8sClient != nil {
		mcpSecrets = k8s.NewMCPSecrets(k8sClient)
	}
	if ipcManager != nil {
		mcpRuntime = ipcManager
	}
	mcpService := mcp.New(store, mcpSecrets, mcpRuntime, facts)
	var larkSecrets connections.LarkSecrets
	if k8sClient != nil {
		larkSecrets = k8s.NewLarkSecrets(k8sClient)
	}
	larkService := connections.NewLark(store, larkSecrets, mcpRuntime)
	larkService.SetEnvironment(facts)
	creator.SetLarkService(larkService)
	pluginService := plugins.New(mcpRuntime, facts)
	pluginService.ConfigureLibrary(store, github.FetchPluginCatalog)
	if err := mcpService.Recover(ctx); err != nil {
		logger.Error("MCP operation recovery failed")
		os.Exit(1)
	}
	creator.SetMCPService(mcpService)

	// 4. 只管理 TS runtime 进程 / IPC 通道，不订阅事件治理原生会话。
	if cfg.RuntimeTransport == "tcp" {
		logger.Info("runtime transport=tcp：连接管理器已装配（容器 IPC 通道）")
	} else {
		rt := workerops.New(logger)
		defer rt.Stop()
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
	}

	// gateway 客户端：启动期构造一次，HTTP 管理代理与 execution 共用。
	gateway, err := gatewayclient.NewHTTPClient(cfg.GatewayAdminURL, cfg.GatewayAdminToken, nil)
	if err != nil {
		logger.Error("gateway client 配置非法", "err", err)
		os.Exit(1)
	}
	if cfg.GatewayAdminToken == "" {
		logger.Warn("gateway admin token 未配置；gateway 管理代理将返回 503")
	}
	creator.SetResponsesUpstream(func(ctx context.Context) (string, error) {
		view, err := gateway.ListProtocolUpstreams(ctx, "responses")
		if err != nil || view.ActiveAlias == nil {
			return "", err
		}
		return *view.ActiveAlias, nil
	})
	// http server（探针 + 认证 + API）
	srv := httpsrv.NewServerWithCreator(cfg, httpsrv.Repositories{
		Containers: store, Combinations: store, Catalog: store, TaskAssets: store,
		Skills: store, Instructions: store, Connections: store, Audit: store, Health: store,
	}, logger, gateway, creator, lifecycle, skillsApp, skills.New(store), instructionsApp, codexService, configApp)
	srv.SetAccounts(accountService)
	srv.SetOMPConfigService(ompService)
	srv.SetGitHubConfigService(githubService)
	srv.SetLarkService(larkService)
	srv.SetMCPService(mcpService)
	srv.SetPluginService(pluginService)
	var envService *environment.Service
	if cfg.AdmissionNamespace != "" {
		envService = environment.New(store, registry.RegistryClient{}, k8sClient, cfg.AdmissionNamespace, cfg.EnvironmentRegistries)
		srv.SetEnvironmentService(envService)
	}
	if cfg.ExecutionToken != "" {
		files, err := execservice.OpenFileStore(execservice.StoreRoot)
		if err != nil {
			logger.Error("execution store 打开失败", "err", err)
			os.Exit(1)
		}
		defer files.Close()
		execSvc := execservice.New(store, files, envService, logger)
		if err := execSvc.SetOrchestration(k8sClient, gateway, cfg.ExecutionCPImage); err != nil {
			logger.Error("execution dependencies missing")
			os.Exit(1)
		}
		_, instanceErr := waitExecutionGatewayInstance(ctx, gateway.ExecutionInstance, executionGatewayBudget, executionGatewayInterval)
		if instanceErr != nil {
			logger.Error("execution gateway instance unavailable", "reason", executionGatewayReason(instanceErr))
			os.Exit(1)
		}
		// 在提供执行服务之前同步回收崩溃残留：此时没有活跃写入者。
		if err := execSvc.Recover(ctx); err != nil {
			logger.Error("execution 残留回收失败", "err", err)
			os.Exit(1)
		}
		srv.SetExecutionService(execSvc)
		go execSvc.RunCleanup(ctx, time.Hour)
		go execSvc.RunReconcile(ctx)
	}
	if ipcManager != nil {
		mgr := ipcManager
		// 容器详情 runtime 一等字段：无句柄 → unregistered（tcp 态恒有该对象）
		srv.SetRuntimeSnapshotProvider(func(containerID string) (workerops.Snapshot, bool) {
			snap, _ := mgr.Snapshot(containerID)
			return snap, true
		})

	}
	httpServer := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: httpsrv.WithConsole(srv.Handler(), os.DirFS("console")),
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
		go runLifecycleBackground(ctx, lifecycle, logger)
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdown); err != nil {
			logger.Error("control-plane shutdown", "err", err)
		}
	}()
	logger.Info("control-plane listening", "addr", cfg.ListenAddr)
	if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
		logger.Error("http server", "err", err)
		stop()
	}
	stop()
	<-shutdownDone
}

// runLifecycleBackground is shared by production and its lifecycle regression test.
// Automatic idle reclamation has no background task or activity source.
func runLifecycleBackground(ctx context.Context, lifecycle *residentenv.Service, logger *slog.Logger) {
	if err := residentenv.NewReconciler(lifecycle, logger).Run(ctx); err != nil {
		logger.Error("reconcile stopped", "err", err)
	}
}

// runAdopt 存量 worker 纳管登记 CLI 路径（#91）：复用 server 同源的 config /
// SQLite / Kubernetes wiring and environment.AdoptExisting, then exits. Kubernetes
// 配置（Bearer token）；纯登记不占端口、不启动 reconciler。
func runAdopt(ctx context.Context, cfg *config.Config, containerID string) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if !cfg.K8sConfigured {
		logger.Error("adopt 需要 Kubernetes 配置（CONTROL_PLANE_K8S_*）")
		os.Exit(1)
	}
	store, err := sqlite.Open(ctx, cfg.DBPath)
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
	if err := residentenv.AdoptExisting(ctx, store, client, client, containerID, logger); err != nil {
		logger.Error("纳管失败", "container", containerID, "err", err)
		os.Exit(1)
	}
}
