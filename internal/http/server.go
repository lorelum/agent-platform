// Package http 控制面 HTTP 层：版本化路由、统一错误 envelope、健康探针和认证。
//
// ADR 0001：net/http（stdlib 1.22+ ServeMux），Go 编排面只通过领域接口访问
// session/storage；未接入 lifecycle、k8s、SSE Hub 的目标端点不在本包注册。
package http

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lorelum/agent-platform/internal/config"
	"github.com/lorelum/agent-platform/internal/gatewayclient"
	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/lifecycle"
	"github.com/lorelum/agent-platform/internal/runtime"
	"github.com/lorelum/agent-platform/internal/session"
	"github.com/lorelum/agent-platform/internal/storage"
)

const maxJSONBodyBytes = 1 << 20

// Server 控制面 HTTP 服务。
type Server struct {
	cfg       *config.Config
	store     *storage.Store
	sessMgr   *session.Manager
	gateway   gatewayclient.Client
	logReader k8s.LogReader
	creator   *lifecycle.Creator
	logger    *slog.Logger
	mux       *http.ServeMux
	// runtimeSnap IPC 通道快照提供方（tcp 部署态 = runtime.Manager；nil = stdio 本地形态）。
	runtimeSnap func(containerID string) (runtime.Snapshot, bool)
	// activity 活动快照提供方（#117：tcp 部署态 = main 适配器包装 Manager；
	// nil = 未装配，详情 API 省略 activitySnapshot 字段）。
	activity func(ctx context.Context, containerID string) (lifecycle.ActivitySnapshot, error)
	// upstream 上游名单拉取（k8s.Client 读网关 Secret + 代理 GET /v1/models）；
	// nil = 未装配 Kubernetes，端点显式 503。
	upstream k8s.UpstreamFetcher
}

// NewServer 组装 HTTP 服务（路由 + 中间件）。
func NewServer(cfg *config.Config, store *storage.Store, sessMgr *session.Manager, logger *slog.Logger) *Server {
	return newServer(cfg, store, sessMgr, logger, nil, nil)
}

// NewServerWithGateway 允许测试注入 Gateway client；生产调用使用 cfg 中的地址和 token。
func NewServerWithGateway(cfg *config.Config, store *storage.Store, sessMgr *session.Manager, logger *slog.Logger, gw gatewayclient.Client) *Server {
	return newServer(cfg, store, sessMgr, logger, gw, nil)
}

// NewServerWithCreator 组装真实的容器创建编排器。
func NewServerWithCreator(cfg *config.Config, store *storage.Store, sessMgr *session.Manager, logger *slog.Logger, creator *lifecycle.Creator) *Server {
	return newServer(cfg, store, sessMgr, logger, nil, creator)
}

func newServer(cfg *config.Config, store *storage.Store, sessMgr *session.Manager, logger *slog.Logger, gw gatewayclient.Client, creator *lifecycle.Creator) *Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if gw == nil {
		adminURL, dataURL := gatewayclient.DefaultAdminURL, gatewayclient.DefaultDataURL
		var token string
		if cfg != nil {
			if cfg.GatewayAdminURL != "" {
				adminURL = cfg.GatewayAdminURL
			}
			if cfg.GatewayDataURL != "" {
				dataURL = cfg.GatewayDataURL
			}
			token = cfg.GatewayAdminToken
		}
		var err error
		gw, err = gatewayclient.NewHTTPClient(adminURL, dataURL, token, nil)
		if err != nil {
			logger.Error("gateway client 配置非法", "err", err)
			gw = nil
		}
		if token == "" {
			logger.Warn("gateway admin token 未配置；gateway 管理代理将返回 503")
		}
	}
	var logReader k8s.LogReader
	if cfg != nil && cfg.K8sConfigured {
		reader, err := k8s.NewRESTLogReader(cfg.K8sAPIURL, k8s.ClientAuth{
			BearerToken:     cfg.K8sToken,
			BearerTokenFile: cfg.K8sTokenFile,
		}, cfg.K8sCAFile, cfg.K8sNamespace, nil)
		if err != nil {
			logger.Error("Kubernetes logs reader 配置非法", "err", err)
		} else {
			logReader = reader
		}
	}
	s := &Server{cfg: cfg, store: store, sessMgr: sessMgr, gateway: gw, logReader: logReader, creator: creator, logger: logger, mux: http.NewServeMux()}
	s.routes()
	return s
}

// SetRuntimeSnapshotProvider 装配 IPC 通道快照提供方（tcp 部署态 = runtime.Manager；
// 容器详情的 runtime 一等字段）。stdio 本地形态不调用（字段省略）。
func (s *Server) SetRuntimeSnapshotProvider(f func(containerID string) (runtime.Snapshot, bool)) {
	s.runtimeSnap = f
}

// SetUpstreamFetcher 装配上游名单拉取（tcp/k8s 部署态 = k8s.Client）。
// 未装配时 /v1/catalog/upstream-models 显式 503。
func (s *Server) SetUpstreamFetcher(f k8s.UpstreamFetcher) { s.upstream = f }

func (s *Server) routes() {
	// 健康探针：不走业务鉴权；路径保持不变。
	s.mux.Handle("/healthz", methodHandler("GET", s.handleHealthz))
	s.mux.Handle("/readyz", methodHandler("GET", s.handleReadyz))

	// 登录是唯一不要求已有 Bearer 的 /v1 业务入口。
	s.mux.Handle("/v1/auth/login", methodHandler("POST", s.handleLogin))

	// 资源路径不携带 method，让错误 method 也能返回统一 JSON envelope。
	s.mux.Handle("/v1/containers", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleListContainers, http.MethodPost: s.handleCreateContainer})))
	s.mux.Handle("/v1/containers/{containerID}", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetContainer, http.MethodDelete: s.handlePurge}, http.MethodPost)))
	s.mux.Handle("/v1/containers/{containerID}/release", s.requireAuth(methodHandler("POST", s.handleRelease)))
	s.mux.Handle("/v1/containers/{containerID}/config", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetContainerConfig, http.MethodPut: s.handleUpdateContainerConfig})))
	s.mux.Handle("/v1/containers/{containerID}/logs", s.requireAuth(methodHandler("GET", s.handleContainerLogs)))
	s.mux.Handle("/v1/containers/{containerID}/idle-policy", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetIdlePolicy, http.MethodPost: s.handleSetIdlePolicy})))
	s.mux.Handle("/v1/containers/{containerID}/session", s.requireAuth(methodHandler("POST", s.handleCreateSession)))
	s.mux.Handle("/v1/containers/{containerID}/threads", s.requireAuth(methodHandler("GET", s.handleListThreads)))
	s.mux.Handle("/v1/containers/{containerID}/session/{sessionID}", s.requireAuth(methodHandler("GET", s.handleGetSession)))
	s.mux.Handle("/v1/containers/{containerID}/session/{sessionID}/steer", s.requireAuth(methodHandler("POST", s.handleSteerSession)))
	s.mux.Handle("/v1/containers/{containerID}/session/{sessionID}/interrupt", s.requireAuth(methodHandler("POST", s.handleInterruptSession)))

	s.mux.Handle("/v1/gateway/config", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGatewayConfig, http.MethodPut: s.handleGatewayConfigUpdate})))
	s.mux.Handle("/v1/gateway/health", s.requireAuth(methodHandler("GET", s.handleGatewayHealth)))
	s.mux.Handle("/v1/gateway/probe", s.requireAuth(methodHandler("POST", s.handleGatewayProbe)))
	s.mux.Handle("/v1/gateway/models", s.requireAuth(methodHandler("GET", s.handleGatewayModels)))
	s.mux.Handle("/v1/gateway/upstreams", s.requireAuth(methodHandler("GET", s.handleGatewayUpstreams)))
	s.mux.Handle("/v1/gateway/upstreams/{alias}/activate", s.requireAuth(methodHandler("POST", s.handleGatewayUpstreamActivate)))
	s.mux.Handle("/v1/gateway/upstreams/{alias}", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{
		http.MethodPut:    s.handlePutGatewayUpstreamGroup,
		http.MethodDelete: s.handleDeleteGatewayUpstreamGroup,
	})))
	s.mux.Handle("/v1/gateway/upstreams/{alias}/rename", s.requireAuth(methodHandler("POST", s.handleRenameGatewayUpstream)))
	s.mux.Handle("/v1/catalog/profiles", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleListCatalogProfiles, http.MethodPost: s.handleCreateCatalogProfile})))
	s.mux.Handle("/v1/catalog/profiles/{profileID}", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetCatalogProfile, http.MethodPut: s.handleUpdateCatalogProfile, http.MethodDelete: s.handleDeleteCatalogProfile})))
	s.mux.Handle("/v1/catalog/upstream-models", s.requireAuth(methodHandler("GET", s.handleUpstreamModels)))
	s.mux.Handle("/v1/containers/{containerID}/catalog-profile", s.requireAuth(methodHandler("POST", s.handleActivateCatalogProfile)))

	// 未注册的 planned 端点和旧 /api/* 路径都走统一 404。
	s.mux.Handle("/", http.HandlerFunc(s.handleNotFound))
}

func methodHandler(allowed string, next http.HandlerFunc, planned ...string) http.Handler {
	return methodHandlers(map[string]http.HandlerFunc{allowed: next}, planned...)
}

func methodHandlers(handlers map[string]http.HandlerFunc, planned ...string) http.Handler {
	plannedMethods := make(map[string]struct{}, len(planned))
	for _, method := range planned {
		plannedMethods[method] = struct{}{}
	}
	allowed := make([]string, 0, len(handlers))
	for method := range handlers {
		allowed = append(allowed, method)
	}
	sort.Strings(allowed)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if next, ok := handlers[r.Method]; ok {
			next(w, r)
			return
		}
		if _, ok := plannedMethods[r.Method]; ok {
			writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "resource not found")
			return
		}
		w.Header().Set("Allow", strings.Join(allowed, ", "))
		writeAPIError(w, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "method not allowed")
	})
}

// Handler 暴露给 http.Server / 测试。
func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) handleNotFound(w http.ResponseWriter, _ *http.Request) {
	writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "resource not found")
}

// ---- 探针 ----

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		if s.logger != nil {
			s.logger.Error("readyz 存储不可达", "err", err)
		}
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "service unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// ---- 认证 ----

// requireAuth 校验 Authorization: Bearer <token>（与 env CONTROL_PLANE_TOKEN 比对）。
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg == nil || s.cfg.APIToken == "" {
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication is not configured")
			return
		}
		got := bearerToken(r)
		if !constantTimeEq(got, s.cfg.APIToken) {
			writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)-1], prefix[:len(prefix)-1]) && h[len(prefix):] != "" {
		return h[len(prefix):]
	}
	return ""
}

func constantTimeEq(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid login request")
		return
	}
	if s.cfg == nil || s.cfg.APIToken == "" || !constantTimeEq(req.Token, s.cfg.APIToken) {
		writeAPIError(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// ---- Container ----

type ContainerView struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Framework     string `json:"framework"`
	Status        string `json:"status"`
	FailureReason string `json:"failureReason,omitempty"`
}

type ContainerDetailView struct {
	ContainerView
	Version int64 `json:"version"`
	// Runtime IPC 通道快照（tcp 部署态；nil = stdio 本地形态，省略字段）。
	Runtime *runtime.Snapshot `json:"runtime,omitempty"`
	// Activity 活动快照（#117）：Turns nil = unknown；nil = 未装配提供方，省略字段。
	Activity *lifecycle.ActivitySnapshot `json:"activitySnapshot,omitempty"`
}

type containerListResponse struct {
	Items         []ContainerView `json:"items"`
	NextPageToken string          `json:"next_page_token"`
}

func containerViewOf(c storage.Container) ContainerView {
	return ContainerView{ID: c.ID, Name: c.Name, Framework: c.Framework, Status: c.Status, FailureReason: c.FailureReason}
}

type createContainerRequest struct {
	Name             string          `json:"name"`
	Framework        string          `json:"framework"`
	Resources        json.RawMessage `json:"resources,omitempty"`
	Config           json.RawMessage `json:"config,omitempty"`
	CatalogProfileID string          `json:"catalogProfileId,omitempty"`
}

func (s *Server) handleCreateContainer(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container creation unavailable")
		return
	}
	var req createContainerRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid container request")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 128 || strings.ContainsAny(key, "\r\n") {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid Idempotency-Key")
		return
	}
	hash, err := hashCreateRequest(req)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid container request")
		return
	}
	container, _, err := s.creator.Submit(r.Context(), lifecycle.CreateRequest{
		Name: req.Name, Framework: req.Framework, ResourcesJSON: rawOrEmpty(req.Resources), ConfigJSON: rawOrEmpty(req.Config), CatalogProfileID: req.CatalogProfileID, IdempotencyKey: key, RequestHash: hash,
	})
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	w.Header().Set("Location", "/v1/containers/"+container.ID)
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": container.ID, "status": container.Status})
}

func rawOrEmpty(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	return string(raw)
}

func hashCreateRequest(req createContainerRequest) (string, error) {
	value := map[string]any{"name": req.Name, "framework": req.Framework}
	if len(req.Resources) != 0 {
		var v any
		if err := json.Unmarshal(req.Resources, &v); err != nil {
			return "", err
		}
		value["resources"] = v
	}
	if len(req.Config) != 0 {
		var v any
		if err := json.Unmarshal(req.Config, &v); err != nil {
			return "", err
		}
		value["config"] = v
	}
	if req.CatalogProfileID != "" {
		value["catalogProfileId"] = req.CatalogProfileID
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(canonical)), nil
}

func (s *Server) handleListContainers(w http.ResponseWriter, r *http.Request) {
	pageSize := storage.DefaultContainerPageSize
	if raw := r.URL.Query().Get("page_size"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > storage.MaxContainerPageSize {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "page_size must be between 1 and 100")
			return
		}
		pageSize = parsed
	}
	page, err := s.store.ListContainersPage(r.Context(), r.URL.Query().Get("page_token"), pageSize)
	if err != nil {
		if errors.Is(err, storage.ErrInvalid) {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid page parameters")
			return
		}
		if s.logger != nil {
			s.logger.Error("list containers", "err", err)
		}
		writeMappedAPIError(w, err)
		return
	}
	views := make([]ContainerView, 0, len(page.Items))
	for _, c := range page.Items {
		views = append(views, containerViewOf(c))
	}
	writeJSON(w, http.StatusOK, containerListResponse{Items: views, NextPageToken: page.NextPageToken})
}

func (s *Server) handleGetContainer(w http.ResponseWriter, r *http.Request) {
	c, err := s.store.GetContainer(r.Context(), r.PathValue("containerID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	detail := ContainerDetailView{
		ContainerView: containerViewOf(c),
		Version:       c.DesiredRevision,
	}
	if s.runtimeSnap != nil {
		// tcp 部署态：通道快照一等字段（无句柄 → unregistered，非省略——
		// 「从未注册」与「注册过已注销」都是可观察状态）。
		if snap, ok := s.runtimeSnap(c.ID); ok {
			detail.Runtime = &snap
		}
	}
	if s.activity != nil {
		if snap, err := s.activity(r.Context(), c.ID); err == nil {
			detail.Activity = &snap
		} else if s.logger != nil {
			// 快照拉取失败不阻塞详情（机制不可用 ≠ 数据 unknown），仅留痕。
			s.logger.Error("activity snapshot", "container", c.ID, "err", err)
		}
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleUpdateContainerConfig(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version *int64          `json:"version"`
		Config  json.RawMessage `json:"config"`
	}
	if err := decodeJSON(w, r, &req); err != nil || req.Config == nil || req.Version == nil || *req.Version < 0 {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid config request")
		return
	}
	if !storage.IsJSONObject(req.Config) {
		writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "configuration is invalid")
		return
	}
	version, err := s.store.SetDesiredConfigIfRevision(r.Context(), r.PathValue("containerID"), *req.Version, storage.DesiredConfig(req.Config))
	if err != nil {
		if errors.Is(err, storage.ErrInvalid) {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "configuration is invalid")
			return
		}
		if s.logger != nil {
			s.logger.Error("update container config", "err", err)
		}
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "container.config.update", "container:"+r.PathValue("containerID"), map[string]any{"version": version})
	writeJSON(w, http.StatusOK, map[string]int64{"version": version})
}

// ---- Container logs / idle policy ----

func (s *Server) handleContainerLogs(w http.ResponseWriter, r *http.Request) {
	if s.logReader == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "Kubernetes logs unavailable")
		return
	}
	tail := 200
	if raw := r.URL.Query().Get("tail"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 10000 {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "tail must be between 1 and 10000")
			return
		}
		tail = parsed
	}
	follow := false
	if raw := r.URL.Query().Get("follow"); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "follow must be true or false")
			return
		}
		follow = parsed
	}
	container, err := s.store.GetContainer(r.Context(), r.PathValue("containerID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	var refs storage.K8sRefs
	if container.K8sRefsJSON != "" {
		if err := json.Unmarshal([]byte(container.K8sRefsJSON), &refs); err != nil {
			if s.logger != nil {
				s.logger.Error("decode container Kubernetes refs", "container", container.ID, "err", err)
			}
			writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "Kubernetes logs unavailable")
			return
		}
	}
	stream, err := s.logReader.ReadContainerLogs(r.Context(), refs.Deployment, container.Framework, k8s.LogOptions{TailLines: tail, Follow: follow})
	if err != nil {
		if errors.Is(err, k8s.ErrRequestTimeout) {
			writeAPIError(w, http.StatusGatewayTimeout, "INTERNAL", "Kubernetes request timed out")
			return
		}
		if errors.Is(err, k8s.ErrNoDeployment) || errors.Is(err, k8s.ErrNoReadyPod) || errors.Is(err, k8s.ErrUnsupportedFramework) {
			writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container logs unavailable")
			return
		}
		if s.logger != nil {
			s.logger.Error("read container logs", "container", container.ID, "err", err)
		}
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container logs unavailable")
		return
	}
	defer stream.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, readErr := stream.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && r.Context().Err() == nil && s.logger != nil {
				s.logger.Error("container log stream ended with error", "container", container.ID, "err", readErr)
			}
			return
		}
	}
}

func (s *Server) handleGetIdlePolicy(w http.ResponseWriter, r *http.Request) {
	policy, err := s.store.GetIdlePolicy(r.Context(), r.PathValue("containerID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

func (s *Server) handleSetIdlePolicy(w http.ResponseWriter, r *http.Request) {
	var policy storage.IdlePolicy
	if err := decodeJSON(w, r, &policy); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid idle policy request")
		return
	}
	if err := s.store.SetIdlePolicy(r.Context(), r.PathValue("containerID"), policy); err != nil {
		if errors.Is(err, storage.ErrInvalid) {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "idle policy is invalid")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "container.idle_policy.update", "container:"+r.PathValue("containerID"), map[string]any{
		"exempt": policy.Exempt, "idleForMinutes": policy.IdleForMinutes,
	})
	writeJSON(w, http.StatusOK, policy)
}

// ---- Gateway ----

func (s *Server) gatewayClientOrError(w http.ResponseWriter) (gatewayclient.Client, bool) {
	if s.gateway == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "gateway integration is unavailable")
		return nil, false
	}
	return s.gateway, true
}

func (s *Server) handleGatewayConfig(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	view, err := gw.GetConfig(r.Context())
	if err != nil {
		s.logGatewayError("get gateway config", err)
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGatewayConfigUpdate(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	var req gatewayclient.ConfigUpdate
	if err := decodeLimitedJSON(w, r, &req, gatewayclient.MaxConfigBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid gateway config request")
		return
	}
	if (req.UpstreamBaseURL != nil && *req.UpstreamBaseURL == "") || (req.APIKey != nil && *req.APIKey == "") {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "gateway config values must not be empty")
		return
	}
	view, err := gw.UpdateConfig(r.Context(), req)
	if err != nil {
		s.logGatewayError("update gateway config", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "gateway.config.update", "gateway", map[string]any{
		"generation":  view.Generation,
		"fingerprint": view.APIKey.Fingerprint,
		"upstream":    safeGatewayHost(view.UpstreamBaseURL),
	})
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGatewayHealth(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	result, err := gw.GetHealth(r.Context())
	if err != nil {
		s.logGatewayError("get gateway health", err)
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, result.StatusCode, result.View)
}

func (s *Server) handleGatewayProbe(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	result, err := gw.Probe(r.Context())
	if err != nil {
		s.logGatewayError("probe gateway", err)
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, result.StatusCode, result.View)
}

func (s *Server) handleGatewayModels(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	raw, err := gw.ListModels(r.Context())
	if err != nil {
		s.logGatewayError("list gateway models", err)
		writeMappedAPIError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// handleGatewayUpstreams 列出预置上游组与当前生效组（#146 / #156 / ADR 0010）：
// 每组给别名 + baseURL + key 指纹（中转站场景 baseURL 恒定、套餐差别只在 key，
// 指纹是界面上区分与对账的依据）；凭据明文不出接口（Secret 由 CP 直读，既有做法）。
func (s *Server) handleGatewayUpstreams(w http.ResponseWriter, r *http.Request) {
	if s.upstream == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "upstream integration is unavailable")
		return
	}
	groups, activeAlias, err := s.upstream.ListUpstreamGroups(r.Context())
	if err != nil {
		if s.logger != nil {
			s.logger.Error("list gateway upstreams", "err", err)
		}
		writeMappedAPIError(w, err)
		return
	}
	type upstreamsView struct {
		Groups      []k8s.UpstreamGroup `json:"groups"`
		ActiveAlias *string             `json:"activeAlias"`
	}
	view := upstreamsView{Groups: groups}
	if view.Groups == nil {
		view.Groups = []k8s.UpstreamGroup{}
	}
	if activeAlias != "" {
		view.ActiveAlias = &activeAlias
	}
	writeJSON(w, http.StatusOK, view)
}

// handleGatewayUpstreamActivate 切换预置上游组：只把别名转发给网关管理面，
// 凭据拷贝在网关进程内完成（key 不经过控制面内存，ADR 0010）。
func (s *Server) handleGatewayUpstreamActivate(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	alias := r.PathValue("alias")
	if !k8s.ValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	view, err := gw.ActivateUpstream(r.Context(), alias)
	if err != nil {
		s.logGatewayError("activate gateway upstream", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "gateway.upstream.activate", "gateway", map[string]any{
		"alias":       alias,
		"generation":  view.Generation,
		"fingerprint": view.APIKey.Fingerprint,
		"upstream":    safeGatewayHost(view.UpstreamBaseURL),
	})
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) logGatewayError(operation string, err error) {
	if s.logger != nil {
		s.logger.Error(operation, "err", err)
	}
}

// handlePutGatewayUpstreamGroup 建/整体替换一个预置上游组（#156）：值经本层转发给
// 网关管理面写 Secret 的预置组键——与手输上游 PUT /v1/gateway/config 同一条信任边界
// （明文只过转发，控制面不落库、不回显；日志与审计只写 baseURL 与指纹）。
func (s *Server) handlePutGatewayUpstreamGroup(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	alias := r.PathValue("alias")
	if !k8s.ValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	var req gatewayclient.UpstreamGroupPut
	if err := decodeLimitedJSON(w, r, &req, gatewayclient.MaxConfigBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid upstream group request")
		return
	}
	if req.BaseURL == "" || req.APIKey == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "baseURL and apiKey are both required")
		return
	}
	view, err := gw.PutUpstreamGroup(r.Context(), alias, req.BaseURL, req.APIKey)
	if err != nil {
		s.logGatewayError("put gateway upstream group", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "gateway.upstream.put", "gateway", map[string]any{
		"alias":       view.Alias,
		"fingerprint": view.KeyFingerprint,
		"upstream":    safeGatewayHost(view.BaseURL),
	})
	writeJSON(w, http.StatusOK, view)
}

// handleDeleteGatewayUpstreamGroup 删除一个预置上游组（#156）。引用守卫在本层做
// （只有控制面知道 profile 引用）：仍有 profile 指向该别名 → 409 点名，先重绑再删。
// 删除不触碰生效槽——运行中的上游不受影响，只让生效组判定变为「无匹配组」。
func (s *Server) handleDeleteGatewayUpstreamGroup(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	alias := r.PathValue("alias")
	if !k8s.ValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	if refs, err := s.profilesReferencing(r.Context(), alias); err != nil {
		writeMappedAPIError(w, err)
		return
	} else if len(refs) > 0 {
		writeAPIError(w, http.StatusConflict, "CONFLICT", "preset upstream group is still referenced by catalog profiles: "+strings.Join(refs, ", "))
		return
	}
	existed, err := gw.DeleteUpstreamGroup(r.Context(), alias)
	if err != nil {
		s.logGatewayError("delete gateway upstream group", err)
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "gateway.upstream.delete", "gateway", map[string]any{
		"alias":   alias,
		"existed": existed,
	})
	writeJSON(w, http.StatusOK, map[string]any{"alias": alias, "existed": existed})
}

// handleRenameGatewayUpstream 改预置组别名（#156）：网关先在单次写入内改键名（只改名
// 不改值、不碰生效槽；生效组判定按值全等会自动跟到新名），随后本层把引用旧名的
// profile 重绑到新名——跨存储无法真原子，失败逐条列出不回滚（键名已改，回滚只会
// 制造二次悬空引用）。
func (s *Server) handleRenameGatewayUpstream(w http.ResponseWriter, r *http.Request) {
	gw, ok := s.gatewayClientOrError(w)
	if !ok {
		return
	}
	alias := r.PathValue("alias")
	if !k8s.ValidUpstreamAlias(alias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "alias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	var req gatewayclient.UpstreamGroupRename
	if err := decodeLimitedJSON(w, r, &req, gatewayclient.MaxConfigBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid upstream rename request")
		return
	}
	if !k8s.ValidUpstreamAlias(req.NewAlias) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "newAlias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)")
		return
	}
	if req.NewAlias == alias {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "newAlias must differ from alias")
		return
	}
	view, err := gw.RenameUpstreamGroup(r.Context(), alias, req.NewAlias)
	if err != nil {
		s.logGatewayError("rename gateway upstream group", err)
		writeMappedAPIError(w, err)
		return
	}
	rebound, failed := s.rebindProfileAlias(r.Context(), alias, req.NewAlias)
	s.recordAudit(r.Context(), "gateway.upstream.rename", "gateway", map[string]any{
		"alias":    alias,
		"newAlias": req.NewAlias,
		"rebound":  len(rebound),
		"failed":   len(failed),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"group":   view,
		"rebound": rebound,
		"failed":  failed,
	})
}

// profilesReferencing 返回 upstreamAlias 指向该别名的 profile id（升序）。
func (s *Server) profilesReferencing(ctx context.Context, alias string) ([]string, error) {
	if s.store == nil {
		return nil, nil
	}
	profiles, err := s.store.ListCatalogProfiles(ctx)
	if err != nil {
		return nil, err
	}
	refs := make([]string, 0)
	for _, p := range profiles {
		if p.UpstreamAlias == alias {
			refs = append(refs, p.ID)
		}
	}
	return refs, nil
}

// rebindProfileAlias 把引用 from 的 profile 改绑到 to（改名编排的第二段）。返回
// 已重绑与失败清单；失败不回滚（键名已改，回滚只会制造二次悬空引用）。
func (s *Server) rebindProfileAlias(ctx context.Context, from, to string) ([]string, []map[string]string) {
	rebound := []string{}
	failed := []map[string]string{}
	if s.store == nil {
		return rebound, failed
	}
	profiles, err := s.store.ListCatalogProfiles(ctx)
	if err != nil {
		return rebound, []map[string]string{{"profileId": "*", "reason": "list catalog profiles failed"}}
	}
	for _, p := range profiles {
		if p.UpstreamAlias != from {
			continue
		}
		next := p
		next.UpstreamAlias = to
		if err := s.store.UpdateCatalogProfile(ctx, p.ID, &next); err != nil {
			failed = append(failed, map[string]string{"profileId": p.ID, "reason": "update catalog profile failed"})
			continue
		}
		rebound = append(rebound, p.ID)
	}
	return rebound, failed
}

func safeGatewayHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// ---- Container config ----

type containerConfigView struct {
	Version int64           `json:"version"`
	Config  json.RawMessage `json:"config"`
}

func (s *Server) handleGetContainerConfig(w http.ResponseWriter, r *http.Request) {
	cfg, version, err := s.store.GetDesiredConfig(r.Context(), r.PathValue("containerID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, containerConfigView{Version: version, Config: cfg})
}

func decodeLimitedJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) error {
	if r.ContentLength > limit {
		return errors.New("request body too large")
	}
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("request contains multiple JSON values")
		}
		return err
	}
	return nil
}

func (s *Server) recordAudit(_ context.Context, action, target string, detail any) {
	// 审计记录描述已经发生的副作用，不能绑定到客户端请求的生命周期。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := json.Marshal(detail)
	if err != nil {
		s.logAuditError(action, err)
		return
	}
	err = s.store.AppendAuditLog(ctx, &storage.AuditLog{
		ID: "audit-" + newTraceID(), Who: "admin", Action: action, Target: target, DetailJSON: string(raw),
	})
	if err != nil {
		s.logAuditError(action, err)
	}
}

func (s *Server) logAuditError(action string, err error) {
	if s.logger != nil {
		s.logger.Error("audit log failed", "action", action, "err", err)
	}
}

// ---- Session ----

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model,omitempty"`
		Cwd   string `json:"cwd,omitempty"`
		Input string `json:"input,omitempty"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid session request")
		return
	}
	if s.sessMgr == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "session manager unavailable")
		return
	}
	// 唤醒钩子（#117）：released 容器的 session start 同步唤醒（Scale 1 + 重供给）
	// 再开新会话；failed/deleting 拒 409。
	if err := s.wakeContainerIfReleased(r.Context(), r.PathValue("containerID")); err != nil {
		if s.logger != nil {
			s.logger.Error("wake container for session", "err", err)
		}
		writeMappedAPIError(w, err)
		return
	}
	sessionID, err := s.sessMgr.Start(r.Context(), session.StartParams{
		Agent: r.PathValue("containerID"), Cwd: req.Cwd, Model: req.Model, Input: req.Input,
	})
	if err != nil {
		if s.logger != nil {
			s.logger.Error("start session", "err", err)
		}
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"sessionId": sessionID, "status": "running", "model": req.Model})
}

func (s *Server) sessionInContainer(ctx context.Context, containerID, sessionID string) error {
	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if sess.ContainerID != containerID {
		return fmt.Errorf("session %s: %w", sessionID, storage.ErrNotFound)
	}
	return nil
}

// sessionDetailView 契约 Session schema 投影（getSession）。detached 机制
// 不存在（a1 契约遗留维度），恒 false 按 omitempty 省略——机制不进数据模型。
type sessionDetailView struct {
	SessionID string `json:"sessionId"`
	ThreadID  string `json:"threadId,omitempty"`
	Status    string `json:"status"`
	Detached  bool   `json:"detached,omitempty"`
	Model     string `json:"model,omitempty"`
}

// handleGetSession 会话详情（live #117 发现契约已声明但路由未实现——404）。
func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	if err := s.sessionInContainer(r.Context(), r.PathValue("containerID"), r.PathValue("sessionID")); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	sess, err := s.store.GetSession(r.Context(), r.PathValue("sessionID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sessionDetailView{
		SessionID: sess.ID, ThreadID: sess.ThreadID, Status: sess.Status, Model: sess.Model,
	})
}

func (s *Server) handleSteerSession(w http.ResponseWriter, r *http.Request) {
	containerID, sessionID := r.PathValue("containerID"), r.PathValue("sessionID")
	if err := s.sessionInContainer(r.Context(), containerID, sessionID); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	var req struct {
		Input string `json:"input"`
	}
	if err := decodeJSON(w, r, &req); err != nil || req.Input == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "input is required")
		return
	}
	if s.sessMgr == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "session manager unavailable")
		return
	}
	if err := s.sessMgr.Steer(r.Context(), sessionID, req.Input); err != nil {
		if s.logger != nil {
			s.logger.Error("steer session", "session", sessionID, "err", err)
		}
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "session steer failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "steered"})
}

func (s *Server) handleInterruptSession(w http.ResponseWriter, r *http.Request) {
	containerID, sessionID := r.PathValue("containerID"), r.PathValue("sessionID")
	if err := s.sessionInContainer(r.Context(), containerID, sessionID); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if s.sessMgr == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "session manager unavailable")
		return
	}
	if err := s.sessMgr.Interrupt(r.Context(), sessionID); err != nil {
		if s.logger != nil {
			s.logger.Error("interrupt session", "session", sessionID, "err", err)
		}
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "session interrupt failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "interrupted"})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	return decodeLimitedJSON(w, r, dst, maxJSONBodyBytes)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
