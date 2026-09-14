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
		reader, err := k8s.NewRESTLogReader(cfg.K8sAPIURL, cfg.K8sToken, cfg.K8sCAFile, cfg.K8sClientCertFile, cfg.K8sClientKeyFile, cfg.K8sNamespace, nil)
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
	s.mux.Handle("/v1/containers/{containerID}", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetContainer, http.MethodDelete: s.handleReleaseContainer}, http.MethodPost)))
	s.mux.Handle("/v1/containers/{containerID}/config", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetContainerConfig, http.MethodPut: s.handleUpdateContainerConfig})))
	s.mux.Handle("/v1/containers/{containerID}/logs", s.requireAuth(methodHandler("GET", s.handleContainerLogs)))
	s.mux.Handle("/v1/containers/{containerID}/idle-policy", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetIdlePolicy, http.MethodPost: s.handleSetIdlePolicy})))
	s.mux.Handle("/v1/containers/{containerID}/session", s.requireAuth(methodHandler("POST", s.handleCreateSession)))
	s.mux.Handle("/v1/containers/{containerID}/session/{sessionID}/steer", s.requireAuth(methodHandler("POST", s.handleSteerSession)))
	s.mux.Handle("/v1/containers/{containerID}/session/{sessionID}/interrupt", s.requireAuth(methodHandler("POST", s.handleInterruptSession)))

	s.mux.Handle("/v1/gateway/config", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGatewayConfig, http.MethodPut: s.handleGatewayConfigUpdate})))
	s.mux.Handle("/v1/gateway/health", s.requireAuth(methodHandler("GET", s.handleGatewayHealth)))
	s.mux.Handle("/v1/gateway/probe", s.requireAuth(methodHandler("POST", s.handleGatewayProbe)))
	s.mux.Handle("/v1/gateway/models", s.requireAuth(methodHandler("GET", s.handleGatewayModels)))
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

func (s *Server) handleReleaseContainer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("containerID")
	if s.creator == nil {
		container, err := s.store.GetContainer(r.Context(), id)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		if container.Status == "released" {
			writeJSON(w, http.StatusAccepted, map[string]any{"containerId": id, "status": "released"})
			return
		}
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container release unavailable")
		return
	}
	if err := s.creator.Release(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": id, "status": "released"})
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

// ---- Catalog profiles ----

type catalogProfileRequest struct {
	ID        string          `json:"id"`
	Framework string          `json:"framework"`
	Name      string          `json:"name"`
	Data      json.RawMessage `json:"data"`
}

type catalogProfileView struct {
	ID        string          `json:"id"`
	Framework string          `json:"framework"`
	Name      string          `json:"name"`
	Data      json.RawMessage `json:"data"`
	UpdatedAt string          `json:"updatedAt"`
}

type catalogProfileListResponse struct {
	Items []catalogProfileView `json:"items"`
}

func catalogProfileViewOf(profile storage.CatalogProfile) (catalogProfileView, error) {
	if !storage.IsJSONObject([]byte(profile.DataJSON)) {
		return catalogProfileView{}, errors.New("catalog profile data is not an object")
	}
	return catalogProfileView{ID: profile.ID, Framework: profile.Framework, Name: profile.Name, Data: json.RawMessage(profile.DataJSON), UpdatedAt: profile.UpdatedAt}, nil
}

func (s *Server) handleListCatalogProfiles(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.store.ListCatalogProfiles(r.Context())
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	items := make([]catalogProfileView, 0, len(profiles))
	for _, profile := range profiles {
		view, err := catalogProfileViewOf(profile)
		if err != nil {
			if s.logger != nil {
				s.logger.Error("decode catalog profile", "profile", profile.ID, "err", err)
			}
			writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "catalog profile unavailable")
			return
		}
		items = append(items, view)
	}
	writeJSON(w, http.StatusOK, catalogProfileListResponse{Items: items})
}

func (s *Server) handleGetCatalogProfile(w http.ResponseWriter, r *http.Request) {
	profile, err := s.store.GetCatalogProfile(r.Context(), r.PathValue("profileID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	view, err := catalogProfileViewOf(profile)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "catalog profile unavailable")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func decodeCatalogProfile(w http.ResponseWriter, r *http.Request, requireID bool) (storage.CatalogProfile, bool) {
	var req catalogProfileRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid catalog profile request")
		return storage.CatalogProfile{}, false
	}
	if requireID && strings.TrimSpace(req.ID) == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "catalog profile id is required")
		return storage.CatalogProfile{}, false
	}
	// 渲染级校验前移（#111）：data_json 必须可解析为非空 entries——坏 profile
	// 入库会卡住已绑定容器的 reconcile 期望态渲染。framework 非 codex 不校验
	//（未来框架的 data 语义未定，激活/绑定时 lifecycle 再 fail-closed）。
	if req.Framework == "codex" {
		if _, err := k8s.ParseCatalogEntries(string(req.Data)); err != nil {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "catalog profile data must be {\"entries\":[...]} with complete four-field entries")
			return storage.CatalogProfile{}, false
		}
	}
	return storage.CatalogProfile{ID: req.ID, Framework: req.Framework, Name: req.Name, DataJSON: string(req.Data)}, true
}

func (s *Server) handleCreateCatalogProfile(w http.ResponseWriter, r *http.Request) {
	profile, ok := decodeCatalogProfile(w, r, true)
	if !ok {
		return
	}
	if err := s.store.CreateCatalogProfile(r.Context(), &profile); err != nil {
		if errors.Is(err, storage.ErrInvalid) {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "catalog profile is invalid")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "catalog_profile.create", "catalog_profile:"+profile.ID, map[string]any{"framework": profile.Framework, "name": profile.Name})
	stored, err := s.store.GetCatalogProfile(r.Context(), profile.ID)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	view, err := catalogProfileViewOf(stored)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, view)
}

func (s *Server) handleUpdateCatalogProfile(w http.ResponseWriter, r *http.Request) {
	profile, ok := decodeCatalogProfile(w, r, false)
	if !ok {
		return
	}
	id := r.PathValue("profileID")
	profile.ID = id
	if err := s.store.UpdateCatalogProfile(r.Context(), id, &profile); err != nil {
		if errors.Is(err, storage.ErrInvalid) {
			writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "catalog profile is invalid")
			return
		}
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "catalog_profile.update", "catalog_profile:"+id, map[string]any{"framework": profile.Framework, "name": profile.Name})
	stored, err := s.store.GetCatalogProfile(r.Context(), id)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	view, err := catalogProfileViewOf(stored)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "INTERNAL", "catalog profile unavailable")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleDeleteCatalogProfile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("profileID")
	if err := s.store.DeleteCatalogProfile(r.Context(), id); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	s.recordAudit(r.Context(), "catalog_profile.delete", "catalog_profile:"+id, map[string]any{"status": "deleted"})
	w.WriteHeader(http.StatusNoContent)
}

// ---- Catalog 激活与上游名单（issue #111）----

type activateCatalogProfileRequest struct {
	ProfileID string `json:"profileId"`
}

// handleActivateCatalogProfile 激活 catalog profile（异步 202 语义）：受理
// 校验通过即返回，链体（DB 期望态 → CM patch → pod 重建 → Ready → IPC 重注册）
// 在后台执行，完成/失败经审计事件（container.catalog.activated / failed）可查。
func (s *Server) handleActivateCatalogProfile(w http.ResponseWriter, r *http.Request) {
	if s.creator == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "container orchestration unavailable")
		return
	}
	var req activateCatalogProfileRequest
	if err := decodeLimitedJSON(w, r, &req, maxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid catalog profile activation request")
		return
	}
	if strings.TrimSpace(req.ProfileID) == "" {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "profileId is required")
		return
	}
	containerID := r.PathValue("containerID")
	if err := s.creator.ActivateCatalogProfile(r.Context(), containerID, req.ProfileID); err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"containerId": containerID, "profileId": req.ProfileID, "status": "accepted"})
}

type upstreamModelsResponse struct {
	Models []k8s.UpstreamModel `json:"models"`
}

// handleUpstreamModels 代理拉取当前上游的模型名单（凭据 = 网关当前 Secret；
// v1 只支持查当前上游）。错误分类：503 未配置 / 502 凭据或端点 / 504 超时。
func (s *Server) handleUpstreamModels(w http.ResponseWriter, r *http.Request) {
	if s.upstream == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "upstream models integration is unavailable")
		return
	}
	models, err := s.upstream.FetchUpstreamModels(r.Context())
	if err != nil {
		s.logger.Error("fetch upstream models failed", "err", err)
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, upstreamModelsResponse{Models: models})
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

func (s *Server) logGatewayError(operation string, err error) {
	if s.logger != nil {
		s.logger.Error(operation, "err", err)
	}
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
