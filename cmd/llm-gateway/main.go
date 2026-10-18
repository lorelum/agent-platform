// llm-gateway —— LLM 网关 v2 入口（ADR 0003 / Issue #66）。
// 三监听：数据面 :8080 白名单代理；执行入口 :8082（三协议，逐请求授权，ADR 0021）；
// 管理面 :8081 管理 API + 授权登记 + 进程级 /healthz。
// 配置由 K8s Secret 提供，ServiceAccount 读取并 watch 热载。
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lorelum/agent-platform/internal/gateway"
)

const (
	envDataAddr      = "GATEWAY_DATA_ADDR"
	envExecAddr      = "GATEWAY_EXEC_ADDR"
	envAdminAddr     = "GATEWAY_ADMIN_ADDR"
	envNamespace     = "GATEWAY_NAMESPACE"
	envSecretName    = "GATEWAY_SECRET_NAME"
	envK8sAPI        = "GATEWAY_K8S_API"
	envK8sTokenFile  = "GATEWAY_K8S_TOKEN_FILE"
	envK8sCAFile     = "GATEWAY_K8S_CA_FILE"
	envMaxBodyBytes  = "GATEWAY_MAX_BODY_BYTES"
	envHeaderTimeout = "GATEWAY_HEADER_TIMEOUT"
	envDialTimeout   = "GATEWAY_DIAL_TIMEOUT"
	envIdleTimeout   = "GATEWAY_IDLE_TIMEOUT"
	envProbeTimeout  = "GATEWAY_PROBE_TIMEOUT"
	envHealthTTL     = "GATEWAY_HEALTH_TTL"
	envClusterCIDRs  = "GATEWAY_CLUSTER_SERVICE_CIDRS"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "llm-gateway:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	logger := log.New(os.Stderr, "llm-gateway ", log.LstdFlags|log.LUTC)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// ctx 只约束初始读取（StartStore 内部再包 BootTimeout=30s）；Store 的
	// 运行期生命周期独立、由 defer 的 Close() 终止——本函数里的 ctx 取消
	//（SIGTERM）不会单独遗留热载 goroutine（PR #67 review M1 的生命周期契约）
	store, err := gateway.StartStore(ctx, cfg.source, gateway.StoreOptions{
		Log:          logger,
		MaxBodyBytes: cfg.maxBodyBytes,
		Matrix:       cfg.matrix,
	})
	if err != nil {
		return err
	}
	defer store.Close()

	data := gateway.NewDataPlane(store, gateway.DataPlaneOptions{
		HeaderTimeout: cfg.headerTimeout,
		DialTimeout:   cfg.dialTimeout,
		IdleTimeout:   cfg.idleTimeout,
	})
	execAuth := gateway.NewExecAuth(nil)
	exec := gateway.NewExecPlane(store, execAuth, gateway.ExecPlaneOptions{DataPlaneOptions: gateway.DataPlaneOptions{
		HeaderTimeout: cfg.headerTimeout,
		DialTimeout:   cfg.dialTimeout,
		IdleTimeout:   cfg.idleTimeout,
	}})
	admin := gateway.NewAdminPlane(store, gateway.AdminOptions{
		ProbeTimeout: cfg.probeTimeout,
		HealthTTL:    cfg.healthTTL,
		Exec:         execAuth,
		Log:          logger,
	})
	go execAuth.RunSweeper(ctx, time.Minute)

	// 不设 WriteTimeout：SSE 流式响应无总时长上限（ADR 0003）
	dataSrv := &http.Server{
		Addr:              cfg.dataAddr,
		Handler:           data,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	execSrv := &http.Server{
		Addr:              cfg.execAddr,
		Handler:           exec,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	adminSrv := &http.Server{
		Addr:              cfg.adminAddr,
		Handler:           admin.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 3)
	go func() { errCh <- dataSrv.ListenAndServe() }()
	go func() { errCh <- execSrv.ListenAndServe() }()
	go func() { errCh <- adminSrv.ListenAndServe() }()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = dataSrv.Close()
			_ = execSrv.Close()
			_ = adminSrv.Close()
			return fmt.Errorf("监听失败: %w", err)
		}
	case <-ctx.Done():
	}
	logger.Print("停机中（在途请求 drain 上限 30s）")
	shCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var firstErr error
	for _, srv := range []*http.Server{dataSrv, execSrv, adminSrv} {
		if err := srv.Shutdown(shCtx); err != nil {
			_ = srv.Close() // drain 超限则强制断开（SSE 在途流有界收尾）
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

type runtimeConfig struct {
	dataAddr, adminAddr, execAddr string
	source                        gateway.SecretStore
	maxBodyBytes                  int64
	headerTimeout                 time.Duration
	dialTimeout                   time.Duration
	idleTimeout                   time.Duration
	probeTimeout                  time.Duration
	healthTTL                     time.Duration
	matrix                        gateway.UpstreamMatrixPolicy
}

// loadConfig 全部 fail-closed：非法 env 启动即报错，不降级默认继续。
func loadConfig() (runtimeConfig, error) {
	c := runtimeConfig{
		dataAddr:  envStr(envDataAddr, ":8080"),
		execAddr:  envStr(envExecAddr, ":8082"),
		adminAddr: envStr(envAdminAddr, ":8081"),
	}
	var err error
	if c.maxBodyBytes, err = envInt64(envMaxBodyBytes, gateway.DefaultMaxBodyBytes); err != nil {
		return c, err
	}
	if c.maxBodyBytes <= 0 {
		return c, fmt.Errorf("%s 必须为正: %d", envMaxBodyBytes, c.maxBodyBytes)
	}
	if c.headerTimeout, err = envDur(envHeaderTimeout, 60*time.Second); err != nil {
		return c, err
	}
	if c.dialTimeout, err = envDur(envDialTimeout, 10*time.Second); err != nil {
		return c, err
	}
	if c.idleTimeout, err = envDur(envIdleTimeout, 300*time.Second); err != nil {
		return c, err
	}
	if c.probeTimeout, err = envDur(envProbeTimeout, 8*time.Second); err != nil {
		return c, err
	}
	if c.healthTTL, err = envDur(envHealthTTL, 30*time.Second); err != nil {
		return c, err
	}
	clusterCIDRs, err := envPrefixes(envClusterCIDRs)
	if err != nil {
		return c, err
	}
	c.matrix = gateway.UpstreamMatrixPolicy{ClusterServiceCIDRs: clusterCIDRs}

	store, err := gateway.NewK8sRESTStore(
		envStr(envK8sAPI, "https://kubernetes.default.svc"),
		envStr(envNamespace, defaultNamespace()),
		envStr(envSecretName, "llm-gateway-secrets"),
		envStr(envK8sTokenFile, "/var/run/secrets/kubernetes.io/serviceaccount/token"),
		envStr(envK8sCAFile, "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"),
	)
	if err != nil {
		return c, err
	}
	c.source = store
	return c, nil
}

// defaultNamespace：Pod 内读 namespace 投影文件；本地（无文件）回退 agents。
func defaultNamespace() string {
	b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return "agents"
	}
	if ns := strings.TrimSpace(string(b)); ns != "" {
		return ns
	}
	return "agents"
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envDur(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s 非法 duration %q: %w", key, v, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s 必须为正: %q", key, v)
	}
	return d, nil
}

// envPrefixes 解析逗号分隔的 IPv4 CIDR；空值 = 不开放 ClusterIP。非法输入
// 直接启动失败；带主机位的 CIDR 规范化为掩码，避免展示与匹配口径分叉。
func envPrefixes(key string) ([]netip.Prefix, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	prefixes := make([]netip.Prefix, 0, len(parts))
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("%s 第 %d 项为空", key, i+1)
		}
		prefix, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("%s 第 %d 项非法 %q: %w", key, i+1, part, err)
		}
		if !prefix.Addr().Is4() {
			return nil, fmt.Errorf("%s 第 %d 项必须是 IPv4 CIDR: %q", key, i+1, part)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes, nil
}

func envInt64(key string, def int64) (int64, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s 非法整数 %q: %w", key, v, err)
	}
	return n, nil
}
