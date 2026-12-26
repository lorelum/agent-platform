// control-plane wires domain use cases and authenticated worker TCP IPC.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/github"
	httpsrv "github.com/lorelum/agent-platform/internal/controlplane/adapters/httpapi"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/registry"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/runworker"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	residentenv "github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
	execservice "github.com/lorelum/agent-platform/internal/controlplane/execution/service"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/native/omp"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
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
	slog.SetDefault(logger)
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

	app, err := assembleControlPlane(ctx, cfg, store, logger)
	if err != nil {
		os.Exit(1)
	}
	defer app.cleanup()

	if app.execSvc != nil {
		go app.execSvc.RunCleanup(ctx, time.Hour)
		go app.execSvc.RunReconcile(ctx)
	}

	httpServer := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: httpsrv.WithConsole(app.server.Handler(), os.DirFS("console")),
	}

	if cfg.PaseoExposureEnabled {
		admission, err := startPaseoAdmission(cfg, store, app.k8sClient, app.lifecycle, app.agentRuns, logger)
		if err != nil {
			logger.Error("Paseo admission startup", "err", err)
			os.Exit(1)
		}
		defer admission.Close()
	}

	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		logger.Error("bind control-plane listener", "addr", cfg.ListenAddr, "err", err)
		os.Exit(1)
	}
	defer listener.Close()

	// 7. listener 先绑定，reconcile 在后台执行，避免首轮 WaitReady 阻塞探针。
	var lifecycleDone chan struct{}
	if cfg.K8sConfigured {
		lifecycleDone = make(chan struct{})
		go func() {
			defer close(lifecycleDone)
			runLifecycleBackground(ctx, app.lifecycle, logger)
		}()
	}
	var sandboxDone chan struct{}
	if app.sandboxSvc != nil {
		sandboxDone = make(chan struct{})
		go func() {
			defer close(sandboxDone)
			app.sandboxSvc.Run(ctx)
		}()
	}
	runsDone := make(chan struct{})
	go func() {
		defer close(runsDone)
		app.agentRuns.Serve(ctx)
	}()
	schedulesDone := make(chan struct{})
	go func() {
		defer close(schedulesDone)
		app.agentRuns.ServeSchedules(ctx)
	}()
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
	<-runsDone
	<-schedulesDone
	if sandboxDone != nil {
		<-sandboxDone
	}
	if lifecycleDone != nil {
		<-lifecycleDone
	}
}

type assembledControlPlane struct {
	server     *httpsrv.Server
	lifecycle  *residentenv.Service
	agentRuns  *agentrun.Service
	execSvc    *execservice.Service
	sandboxSvc *sandbox.Service
	k8sClient  *k8s.Client
	cleanup    func()
}

// assembleSandboxService wires the independent Sandbox service using fixed execution
// namespace ap-sandbox, reusing k8sClient, SQLite, Sandbox TLS trust, and (when
// gateway admin credentials are configured) the existing gatewayclient without
// touching registry or legacy Pi admission.
func assembleSandboxService(ctx context.Context, cfg *config.Config, store *sqlite.Store, k8sClient *k8s.Client, gateway *gatewayclient.HTTPClient, logger *slog.Logger) (*sandbox.Service, error) {
	if !cfg.SandboxEnabled {
		return nil, nil
	}
	if k8sClient == nil {
		return nil, fmt.Errorf("sandbox requires Kubernetes configuration")
	}
	sandboxAdapter, err := k8sClient.NewSandboxAdapter(config.SandboxExecutionNamespace)
	if err != nil {
		return nil, fmt.Errorf("sandbox adapter: %w", err)
	}
	serverCASecret := cfg.SandboxServerCASecret
	if serverCASecret == "" {
		serverCASecret = config.DefaultSandboxServerCASecret
	}
	clientSecret := cfg.SandboxClientSecret
	if clientSecret == "" {
		clientSecret = config.DefaultSandboxClientSecret
	}
	if err := sandboxAdapter.ConfigureSandboxTLS(ctx, k8s.SandboxTLSRefs{
		ServerCASecret: serverCASecret,
		ClientSecret:   clientSecret,
	}); err != nil {
		return nil, fmt.Errorf("sandbox TLS: %w", err)
	}
	sandboxRuntime, err := k8s.NewSandboxRuntime(sandboxAdapter)
	if err != nil {
		return nil, fmt.Errorf("sandbox runtime: %w", err)
	}
	var gwAuthorizer sandbox.GatewayAuthorizer
	if gateway != nil && cfg.GatewayAdminToken != "" {
		gwAdapter, err := gatewayclient.NewSandboxGatewayAdapter(gateway)
		if err != nil {
			return nil, fmt.Errorf("sandbox gateway adapter: %w", err)
		}
		gwAuthorizer = gwAdapter
	}
	callers := make([]sandbox.CallerPolicy, 0, len(cfg.SandboxCallers))
	for _, c := range cfg.SandboxCallers {
		callers = append(callers, c.CallerPolicy)
	}
	svc, err := sandbox.New(store, sandboxRuntime, sandbox.Options{
		GlobalMaxActive:  cfg.SandboxGlobalMaxActive,
		GlobalMaxQueued:  cfg.SandboxGlobalMaxQueued,
		TimeLimits:       cfg.SandboxTimeLimits,
		Callers:          callers,
		Templates:        cfg.SandboxTemplates,
		InternetEnabled:  cfg.SandboxInternetEnabled,
		Gateway:          gwAuthorizer,
		GatewayClusterIP: cfg.SandboxGatewayClusterIP,
		Logger:           logger,
	})
	if err != nil {
		return nil, fmt.Errorf("sandbox service: %w", err)
	}
	if _, err := svc.RecoverOnStartup(ctx); err != nil {
		return nil, fmt.Errorf("sandbox startup recovery: %w", err)
	}
	return svc, nil
}

func assembleControlPlane(ctx context.Context, cfg *config.Config, store *sqlite.Store, logger *slog.Logger) (*assembledControlPlane, error) {
	var closers []func()
	closeAll := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	ok := false
	defer func() {
		if !ok {
			closeAll()
		}
	}()

	accountService, err := accounts.New(store)
	if err != nil {
		logger.Error("accounts 初始化失败", "err", err)
		return nil, fmt.Errorf("accounts: %w", err)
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
			return nil, fmt.Errorf("kubernetes client: %w", err)
		}
		k8sClient, operator, waiter = client, client, client
	}

	// Worker IPC is available only with Kubernetes resource and token access.
	var ipcManager *workerops.Manager
	var mgrRegistrar *workerops.ManagerRegistrar
	registrar := residentenv.NewUnavailableRuntimeRegistrar()
	if cfg.K8sConfigured {
		tokenSrc, err := k8s.NewIPCTokenSource(k8sClient)
		if err != nil {
			logger.Error("ipc token source 初始化失败", "err", err)
			return nil, fmt.Errorf("ipc token source: %w", err)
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
			return nil, fmt.Errorf("omp credential store: %w", err)
		}
		ompSecrets = secrets
	}
	ompService := agentconfig.New(store, ompSecrets)
	var githubSecrets connections.Secrets
	if k8sClient != nil {
		githubSecrets = k8s.NewGitHubSecrets(k8sClient)
	}
	githubService := connections.New(store, githubSecrets, github.NewAccountChecker())
	closers = append(closers, githubService.Close)
	if k8sClient != nil {
		login, err := github.NewLogin(ctx)
		if err != nil {
			logger.Error("GitHub native authorization unavailable", "err", err)
			return nil, fmt.Errorf("github login: %w", err)
		}
		if err := githubService.EnableAuthorization(ctx, login); err != nil {
			logger.Error("GitHub credential cutover failed", "err", err)
			return nil, fmt.Errorf("github authorization: %w", err)
		}
	}

	lifecycle := residentenv.NewService(store, operator, waiter, registrar, cfg.K8sNamespace, logger)
	var catalogReloader agentconfig.CatalogReloader
	var ompReloader agentconfig.OMPConfigReloader
	if ipcManager != nil {
		catalogReloader = codex.NewCatalogReloader(ipcManager)
		ompReloader = omp.NewConfigReloader(ipcManager)
	}
	configApp := agentconfig.NewApplication(store, ompService, lifecycle, catalogReloader, ompReloader)
	if err := configureCentralPaseo(ctx, cfg, k8sClient, lifecycle); err != nil {
		logger.Error("Central Paseo setup failed", "err", err)
		return nil, fmt.Errorf("central paseo setup: %w", err)
	}
	codexService := agentconfig.NewCodexService(store)
	var skillsRuntime skills.SkillsRuntime
	var instructionsRuntime instructions.Runtime
	if ipcManager != nil {
		skillsRuntime, instructionsRuntime = ipcManager, ipcManager
	}
	facts := usecase.ContentFacts{Environment: lifecycle}
	skillsApp := skills.NewApplication(store, skillsRuntime, facts, lifecycle, logger)
	instructionsApp := instructions.NewApplication(store, instructionsRuntime, facts, lifecycle, logger)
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
	pluginService := plugins.New(mcpRuntime, facts)
	pluginService.ConfigureLibrary(store, github.FetchPluginCatalog)
	if err := mcpService.Recover(ctx); err != nil {
		logger.Error("MCP operation recovery failed")
		return nil, fmt.Errorf("mcp recovery: %w", err)
	}

	// gateway 客户端：启动期构造一次，HTTP 管理代理与 execution 共用。
	gateway, err := gatewayclient.NewHTTPClient(cfg.GatewayAdminURL, cfg.GatewayAdminToken, nil)
	if err != nil {
		logger.Error("gateway client 配置非法", "err", err)
		return nil, fmt.Errorf("gateway client: %w", err)
	}
	if cfg.GatewayAdminToken == "" {
		logger.Warn("gateway admin token 未配置；gateway 管理代理将返回 503")
	}

	creator := usecase.NewCreator(usecase.CreatorDeps{
		Store:        store,
		Environment:  lifecycle,
		AgentConfig:  configApp,
		OMPConfig:    ompService,
		GitHub:       githubService,
		Lark:         larkService,
		Skills:       skillsApp,
		Instructions: instructionsApp,
		MCP:          mcpService,
		ResponsesUpstream: func(ctx context.Context) (string, error) {
			view, err := gateway.ListProtocolUpstreams(ctx, "responses")
			if err != nil || view.ActiveAlias == nil {
				return "", err
			}
			return *view.ActiveAlias, nil
		},
		PaseoExposureEnabled: cfg.PaseoExposureEnabled,
		PaseoDomainSuffix:    cfg.PaseoDomainSuffix,
		MaxContainers:        cfg.MaxContainers,
	})

	var runWorkers agentrun.Workers
	var workerClient *runworker.Workers
	if k8sClient != nil {
		workerClient = runworker.New(store, k8sClient)
		if cfg.PaseoExposureEnabled {
			runWorkers = workerClient
		}
	}
	agentRuns := agentrun.New(store, runWorkers, logger)
	lifecycle.SetWorkerReleaseNotifier(agentRuns.NotifyWorkerEvents)
	if k8sClient != nil {
		agentRuns.ConfigureWebhookSecrets(k8sClient)
		agentRuns.ConfigureReleaseWorkers(workerClient)
		lifecycle.SetRunReleaseCoordinator(agentRuns)
	}

	var envService *environment.Service
	if cfg.AdmissionNamespace != "" {
		envService = environment.New(store, registry.RegistryClient{}, k8sClient, cfg.AdmissionNamespace, cfg.EnvironmentRegistries)
	}

	var execSvc *execservice.Service
	if cfg.ExecutionToken != "" {
		files, err := execservice.OpenFileStore(execservice.StoreRoot)
		if err != nil {
			logger.Error("execution store 打开失败", "err", err)
			return nil, fmt.Errorf("execution store: %w", err)
		}
		closers = append(closers, func() { _ = files.Close() })
		execSvc = execservice.New(store, files, envService, logger)
		if err := execSvc.SetOrchestration(k8sClient, gateway, cfg.ExecutionCPImage); err != nil {
			logger.Error("execution dependencies missing")
			return nil, fmt.Errorf("execution orchestration: %w", err)
		}
		_, instanceErr := waitExecutionGatewayInstance(ctx, gateway.ExecutionInstance, executionGatewayBudget, executionGatewayInterval)
		if instanceErr != nil {
			logger.Error("execution gateway instance unavailable", "reason", executionGatewayReason(instanceErr))
			return nil, fmt.Errorf("execution gateway instance: %w", instanceErr)
		}
		// 在提供执行服务之前同步回收崩溃残留：此时没有活跃写入者。
		if err := execSvc.Recover(ctx); err != nil {
			logger.Error("execution 残留回收失败", "err", err)
			return nil, fmt.Errorf("execution recovery: %w", err)
		}
	}

	sandboxSvc, err := assembleSandboxService(ctx, cfg, store, k8sClient, gateway, logger)
	if err != nil {
		logger.Error("sandbox initialization failed", "err", err)
		return nil, err
	}

	var runtimeSnap func(containerID string) (workerops.Snapshot, bool)
	if ipcManager != nil {
		mgr := ipcManager
		// 容器详情 runtime 一等字段：无句柄 → unregistered（tcp 态恒有该对象）
		runtimeSnap = func(containerID string) (workerops.Snapshot, bool) {
			snap, _ := mgr.Snapshot(containerID)
			return snap, true
		}
	}

	// http server（探针 + 认证 + API）
	srv := httpsrv.NewServer(httpsrv.ServerDeps{
		Config: cfg,
		Repositories: httpsrv.Repositories{
			Containers: store, Combinations: store, Catalog: store, TaskAssets: store,
			Skills: store, Instructions: store, Connections: store, Audit: store, Health: store,
		},
		Logger:          logger,
		Gateway:         gateway,
		Creator:         creator,
		Lifecycle:       lifecycle,
		Accounts:        accountService,
		AgentRuns:       agentRuns,
		Skills:          skillsApp,
		SkillContent:    skills.New(store),
		Instructions:    instructionsApp,
		CodexConfig:     codexService,
		AgentConfig:     configApp,
		OMPConfig:       ompService,
		GitHub:          githubService,
		Lark:            larkService,
		MCP:             mcpService,
		Plugins:         pluginService,
		PublicLibrary:   store,
		Environments:    envService,
		Executions:      execSvc,
		Sandboxes:       sandboxSvc,
		RuntimeSnapshot: runtimeSnap,
	})

	ok = true
	return &assembledControlPlane{
		server:     srv,
		lifecycle:  lifecycle,
		agentRuns:  agentRuns,
		execSvc:    execSvc,
		sandboxSvc: sandboxSvc,
		k8sClient:  k8sClient,
		cleanup:    closeAll,
	}, nil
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
