// Package httpapi maps control-plane HTTP routes, authentication and responses.
//
// net/http ServeMux maps requests to domain use cases and the gateway client;
// persistence is supplied through consumer-specific ports (ADR 0033).
package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/gatewayclient"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/workerops"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/connections"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/plugins"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	taskenv "github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/execution/service"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/audit"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxJSONBodyBytes = 1 << 20

// Server 控制面 HTTP 服务。
type Server struct {
	environments    *taskenv.Service
	executions      *service.Service
	sandboxes       *sandbox.Service
	agentRuns       *agentrun.Service
	cfg             *config.Config
	containers      Containers
	combinations    Combinations
	catalog         Catalog
	taskAssets      TaskAssets
	skills          Skills
	instructions    Instructions
	connections     Connections
	audit           Audit
	health          Health
	lifecycle       *environment.Service
	skillsApp       *skills.Application
	skillContent    *skills.Service
	instructionsApp *instructions.Application
	codexConfig     *agentconfig.CodexService
	agentconfig     *agentconfig.Application
	gateway         gatewayclient.Client
	logReader       k8s.LogReader
	creator         *usecase.Creator
	omp             *agentconfig.Service
	github          *connections.Service
	lark            *connections.LarkService
	mcp             *mcp.Service
	plugins         *plugins.Service
	publicLibrary   usecase.PublicLibrary
	logger          *slog.Logger
	mux             *http.ServeMux
	// runtimeSnap 是 workerops.Manager 提供的 TCP IPC 通道快照；无 worker 管理器时为 nil。
	runtimeSnap func(containerID string) (workerops.Snapshot, bool)
	// Browser sessions are process-local; account credential validity belongs to accounts.
	sessions *sessionStore
	accounts *accounts.Service
	// sandboxStreamIdle overrides the 30s stream idle timeout in package-internal tests only.
	sandboxStreamIdle time.Duration
}

// ServerDeps collects external dependencies and narrow repositories for Server.
// Server retains ownership of internal routing, session state, default logger,
// and Kubernetes log reader initialization.
type ServerDeps struct {
	Config          *config.Config
	Repositories    Repositories
	Logger          *slog.Logger
	Gateway         gatewayclient.Client
	Creator         *usecase.Creator
	Lifecycle       *environment.Service
	Accounts        *accounts.Service
	AgentRuns       *agentrun.Service
	Skills          *skills.Application
	SkillContent    *skills.Service
	Instructions    *instructions.Application
	CodexConfig     *agentconfig.CodexService
	AgentConfig     *agentconfig.Application
	OMPConfig       *agentconfig.Service
	GitHub          *connections.Service
	Lark            *connections.LarkService
	MCP             *mcp.Service
	Plugins         *plugins.Service
	PublicLibrary   usecase.PublicLibrary
	Environments    *taskenv.Service
	Executions      *service.Service
	Sandboxes       *sandbox.Service
	RuntimeSnapshot func(containerID string) (workerops.Snapshot, bool)
}

// NewServer wires existing application services and route-specific repositories.
func NewServer(deps ServerDeps) *Server {
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	var logReader k8s.LogReader
	if deps.Config != nil && deps.Config.K8sConfigured {
		reader, err := k8s.NewRESTLogReader(deps.Config.K8sAPIURL, k8s.ClientAuth{
			BearerToken:     deps.Config.K8sToken,
			BearerTokenFile: deps.Config.K8sTokenFile,
		}, deps.Config.K8sCAFile, deps.Config.K8sNamespace, nil)
		if err != nil {
			logger.Error("Kubernetes logs reader 配置非法", "err", err)
		} else {
			logReader = reader
		}
	}
	s := &Server{
		environments:    deps.Environments,
		executions:      deps.Executions,
		sandboxes:       deps.Sandboxes,
		agentRuns:       deps.AgentRuns,
		cfg:             deps.Config,
		containers:      deps.Repositories.Containers,
		combinations:    deps.Repositories.Combinations,
		catalog:         deps.Repositories.Catalog,
		taskAssets:      deps.Repositories.TaskAssets,
		skills:          deps.Repositories.Skills,
		instructions:    deps.Repositories.Instructions,
		connections:     deps.Repositories.Connections,
		audit:           deps.Repositories.Audit,
		health:          deps.Repositories.Health,
		lifecycle:       deps.Lifecycle,
		skillsApp:       deps.Skills,
		skillContent:    deps.SkillContent,
		instructionsApp: deps.Instructions,
		codexConfig:     deps.CodexConfig,
		agentconfig:     deps.AgentConfig,
		gateway:         deps.Gateway,
		logReader:       logReader,
		creator:         deps.Creator,
		omp:             deps.OMPConfig,
		github:          deps.GitHub,
		lark:            deps.Lark,
		mcp:             deps.MCP,
		plugins:         deps.Plugins,
		publicLibrary:   deps.PublicLibrary,
		logger:          logger,
		mux:             http.NewServeMux(),
		runtimeSnap:     deps.RuntimeSnapshot,
		sessions:        newSessionStore(),
		accounts:        deps.Accounts,
	}
	s.routes()
	return s
}
func (s *Server) routes() {
	// 健康探针：不走业务鉴权；路径保持不变。
	s.mux.Handle("/healthz", methodHandler("GET", s.handleHealthz))
	s.mux.Handle("/readyz", methodHandler("GET", s.handleReadyz))

	s.accountRoutes()
	s.agentRunRoutes()
	s.publicResourceRoutes()
	s.mux.Handle("/v1/model-bindings", s.requireUser(methodHandler("GET", s.handleProvidedModels)))
	s.mux.Handle("/v1/provided-models", s.requireUser(methodHandler("GET", s.handleProvidedModels)))
	s.mux.Handle("/v1/containers/{containerID}/connection", s.requireBusiness(methodHandler("GET", s.handleConnection)))
	s.mux.Handle("/v1/auth/login", methodHandler("POST", s.handleLogin))
	s.mux.Handle("/v1/auth/session", methodHandlers(map[string]http.HandlerFunc{
		http.MethodGet:    s.requireUser(http.HandlerFunc(s.handleSession)).ServeHTTP,
		http.MethodDelete: s.handleLogout,
	}))

	// 资源路径不携带 method，让错误 method 也能返回统一 JSON envelope。
	s.mux.Handle("/v1/environments", s.requireAuth(methodHandler("GET", s.handleListEnvironments)))
	s.mux.Handle("/v1/environments/{name}", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetEnvironment, http.MethodPut: s.handleRegisterEnvironment})))
	s.mux.Handle("/v1/environments/{name}/admission", s.requireAuth(methodHandler("POST", s.handleAdmitEnvironment)))
	s.mux.Handle("/v1/executions", s.requireExecutionAuth(methodHandler("POST", s.handleStartExecution)))
	s.mux.Handle("/v1/executions/{id}", s.requireExecutionAuth(s.requireExecutions(methodHandler("GET", s.handleGetExecution))))
	s.mux.Handle("/v1/executions/{id}/cancel", s.requireExecutionAuth(s.requireExecutions(methodHandler("POST", s.handleCancelExecution))))
	s.mux.Handle("/v1/executions/{id}/artifact", s.requireExecutionAuth(s.requireExecutions(methodHandler("GET", s.handleRetrieveArtifact))))
	s.sandboxRoutes()
	s.mux.Handle("/v1/framework-images", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleListFrameworkImages, http.MethodPost: s.handleCreateFrameworkImage})))
	s.mux.Handle("/v1/framework-images/{framework}", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetFrameworkImage, http.MethodPut: s.handleUpdateFrameworkImage, http.MethodDelete: s.handleDeleteFrameworkImage})))
	s.mux.Handle("/v1/resident-agents", s.requireUser(methodHandler(http.MethodGet, s.handleListResidentAgents)))
	s.mux.Handle("/v1/resident-candidate", s.requireUser(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetResidentCandidate, http.MethodPut: s.requireAuth(http.HandlerFunc(s.handleSetResidentCandidate)).ServeHTTP})))
	s.mux.Handle("/v1/omp-configs", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleListOMPConfigs, http.MethodPost: s.handleCreateOMPConfig})))
	s.mux.Handle("/v1/omp-configs/{configID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetOMPConfig, http.MethodPut: s.handleUpdateOMPConfig, http.MethodDelete: s.handleDeleteOMPConfig})))
	s.mux.Handle("/v1/omp-configs/{configID}/export", s.requireBusiness(methodHandler("GET", s.handleExportOMPConfig)))
	s.mux.Handle("/v1/github-configs", s.requireBusiness(methodHandler("GET", s.handleGitHubConfigs)))
	s.mux.Handle("/v1/github-configs/{configID}", s.requireBusiness(methodHandler("DELETE", s.handleGitHubConfig)))
	s.mux.Handle("/v1/github-configs/{configID}/check", s.requireBusiness(methodHandler("POST", s.handleGitHubConfig)))
	s.mux.Handle("/v1/github-authorizations/{attemptID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleGitHubAuthorization, "PUT": s.handleGitHubAuthorization, "DELETE": s.handleGitHubAuthorization})))
	s.larkRoutes()
	s.mux.Handle("/v1/containers/{containerID}/runtime-update", s.requireBusiness(methodHandler("POST", s.handleUpdateResident)))
	s.mux.Handle("/v1/containers/{containerID}/runtime-update-check", s.requireBusiness(methodHandler("GET", s.handleCheckResidentUpdate)))
	s.mux.Handle("/v1/containers/{containerID}/runtime-update-status", s.requireBusiness(methodHandler("GET", s.handleResidentUpdateStatus)))
	s.mux.Handle("/v1/skills", s.requireBusiness(methodHandler("GET", s.handleListSkills)))
	s.mux.Handle("/v1/skills/{skillID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleSkill, "DELETE": s.handleSkill})))
	s.mux.Handle("/v1/skill-imports/{action}", s.requireBusiness(methodHandler("POST", s.handleSkillImport)))
	s.mux.Handle("/v1/skill-templates", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleSkillTemplates, "POST": s.handleSkillTemplates})))
	s.mux.Handle("/v1/skill-templates/{templateID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"PUT": s.handleSkillTemplate, "DELETE": s.handleSkillTemplate})))
	s.mux.Handle("/v1/skill-templates/{templateID}/preview", s.requireBusiness(methodHandler("POST", s.handleInitialSkillsPreview)))
	s.mux.Handle("/v1/containers/{containerID}/skills", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleContainerSkills, "POST": s.handleContainerSkills})))
	s.mux.Handle("/v1/containers/{containerID}/skills/inventory", s.requireBusiness(methodHandler("GET", s.handleSkillsInventory)))
	s.mux.Handle("/v1/containers/{containerID}/skills/{action}", s.requireBusiness(methodHandler("POST", s.handleContainerSkills)))
	s.mux.Handle("/v1/instructions", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleInstructions, "POST": s.handleInstructions})))
	s.mux.Handle("/v1/instructions/{instructionID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleInstruction, "PUT": s.handleInstruction, "DELETE": s.handleInstruction})))
	s.mux.Handle("/v1/instructions/{instructionID}/preview", s.requireBusiness(methodHandler("POST", s.handleInitialInstructionPreview)))
	s.mux.Handle("/v1/containers/{containerID}/instructions", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleContainerInstructions, "POST": s.handleContainerInstructions})))
	s.mux.Handle("/v1/containers/{containerID}/instructions/{action}", s.requireBusiness(methodHandler("POST", s.handleContainerInstructions)))
	s.mux.Handle("/v1/mcp-sources", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleMCPSources, "POST": s.handleMCPSources})))
	s.mux.Handle("/v1/mcp-sources/{sourceID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleMCPSource, "PUT": s.handleMCPSource, "DELETE": s.handleMCPSource})))
	s.mux.Handle("/v1/containers/{containerID}/mcp", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleWorkerMCP, "POST": s.handleWorkerMCP})))
	s.mux.Handle("/v1/containers/{containerID}/mcp/preview", s.requireBusiness(methodHandler("POST", s.handleWorkerMCP)))
	s.mux.Handle("/v1/containers/{containerID}/mcp/native", s.requireBusiness(methodHandler("GET", s.handleWorkerMCPNative)))
	s.mux.Handle("/v1/containers/{containerID}/plugins/{agent}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handleNativePlugins, "POST": s.handleNativePlugins})))
	s.mux.Handle("/v1/containers/{containerID}/plugins/{agent}/review", s.requireBusiness(methodHandler("POST", s.handleNativeHookReview)))
	s.mux.Handle("/v1/plugin-sources", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{"GET": s.handlePluginSources, "POST": s.handlePluginSources})))
	s.mux.Handle("/v1/plugin-sources/{sourceID}/plugins/{pluginName}", s.requireBusiness(methodHandler("DELETE", s.handleDeletePluginEntry)))
	s.mux.Handle("/v1/containers/{containerID}/plugins/{agent}/install", s.requireBusiness(methodHandler("POST", s.handleInstallSavedPlugin)))
	s.mux.Handle("/v1/containers", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleListContainers, http.MethodPost: s.handleCreateContainer})))
	s.mux.Handle("/v1/containers/{containerID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetContainer, http.MethodPost: s.handleRestart, http.MethodDelete: s.handlePurge})))
	s.mux.Handle("/v1/containers/{containerID}/release", s.requireBusiness(methodHandler("POST", s.handleRelease)))
	s.mux.Handle("/v1/containers/{containerID}/config", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetContainerConfig, http.MethodPut: s.handleUpdateContainerConfig})))
	s.mux.Handle("/v1/containers/{containerID}/logs", s.requireBusiness(methodHandler("GET", s.handleContainerLogs)))
	s.mux.Handle("/v1/containers/{containerID}/wake", s.requireBusiness(methodHandler("POST", s.handleWake)))
	s.mux.Handle("/v1/containers/{containerID}/omp-config", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{http.MethodPost: s.handleApplyOMPConfig, http.MethodGet: s.handleOMPConfigStatus})))

	s.mux.Handle("/v1/gateway/config", s.requireAuth(methodHandler(http.MethodGet, s.handleGatewayConfig)))
	s.mux.Handle("/v1/gateway/overview", s.requireAuth(methodHandler(http.MethodGet, s.handleGatewayOverview)))
	s.mux.Handle("/v1/gateway/protocols/{protocol}/config", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGatewayProtocolConfig, http.MethodPut: s.handleGatewayProtocolConfigUpdate})))
	s.mux.Handle("/v1/gateway/protocols/{protocol}/upstreams", s.requireAuth(methodHandler("GET", s.handleGatewayProtocolUpstreams)))
	s.mux.Handle("/v1/gateway/protocols/{protocol}/upstreams/{alias}/activate", s.requireAuth(methodHandler("POST", s.handleGatewayProtocolUpstreamActivate)))
	s.mux.Handle("/v1/gateway/upstreams", s.requireAuth(methodHandler("GET", s.handleGatewayUpstreams)))
	s.mux.Handle("/v1/gateway/upstreams/{alias}", s.requireAuth(methodHandlers(map[string]http.HandlerFunc{
		http.MethodPost:   s.handleWriteGatewayUpstreamGroup,
		http.MethodPatch:  s.handleWriteGatewayUpstreamGroup,
		http.MethodDelete: s.handleDeleteGatewayUpstreamGroup,
	})))
	s.mux.Handle("/v1/gateway/upstreams/{alias}/rename", s.requireAuth(methodHandler("POST", s.handleRenameGatewayUpstream)))
	s.mux.Handle("/v1/catalog/profiles", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleListCatalogProfiles, http.MethodPost: s.handleCreateCatalogProfile})))
	s.mux.Handle("/v1/catalog/profiles/{profileID}", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{http.MethodGet: s.handleGetCatalogProfile, http.MethodPut: s.handleUpdateCatalogProfile, http.MethodDelete: s.handleDeleteCatalogProfile})))
	s.mux.Handle("/v1/catalog/upstream-models", s.requireAuth(methodHandler("GET", s.handleUpstreamModels)))
	s.mux.Handle("/v1/containers/{containerID}/catalog-profile", s.requireBusiness(methodHandlers(map[string]http.HandlerFunc{
		http.MethodPost: s.handleActivateCatalogProfile,
		http.MethodGet:  s.handleGetCatalogActivation,
	})))

	// 未注册的端点和旧 /api/* 路径都走统一 404。
	s.mux.Handle("/", http.HandlerFunc(s.handleNotFound))
}

func methodHandler(allowed string, next http.HandlerFunc) http.Handler {
	return methodHandlers(map[string]http.HandlerFunc{allowed: next})
}

func methodHandlers(handlers map[string]http.HandlerFunc) http.Handler {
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
	if err := s.health.Ping(ctx); err != nil {
		if s.logger != nil {
			s.logger.Error("readyz 存储不可达", "err", err)
		}
		writeAPIError(w, http.StatusServiceUnavailable, "INTERNAL", "service unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// ---- 认证 ----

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

// ---- Container ----

type ContainerView struct {
	ID             string `json:"id"`
	OwnerUserID    string `json:"ownerUserId"`
	OwnerUsername  string `json:"ownerUsername,omitempty"`
	RestorePending bool   `json:"restorePending"`
	CustomEnabled  bool   `json:"customEnabled"`
	Name           string `json:"name"`
	Framework      string `json:"framework"`
	Status         string `json:"status"`
	FailureReason  string `json:"failureReason,omitempty"`
	// Agents 是实例固定组合中实际存在的 agent；尚无固定 refs 时省略。
	Agents []string `json:"agents,omitempty"`
	// Runtime IPC 通道快照；无提供方时省略。
	Runtime *workerops.Snapshot `json:"runtime,omitempty"`
}

type AppliedOMPView struct {
	ConfigID     string `json:"configId"`
	Version      int64  `json:"version"`
	ConfigSHA256 string `json:"configSHA256"`
	ModelsSHA256 string `json:"modelsSHA256"`
	AppliedAt    string `json:"appliedAt"`
}

type ContainerDetailView struct {
	ContainerView
	Version  int64                         `json:"version"`
	Resident *environment.K8sRefs          `json:"resident,omitempty"`
	OMP      *AppliedOMPView               `json:"omp,omitempty"`
	GitHub   *connections.CredentialStatus `json:"github,omitempty"`
	// PaseoURL 仅在暴露面启用且容器 ID 为 ctr-<hex12> 时派生；不猜测
	// 部署域名，也不为历史/非生成形态 ID 编造地址。
	PaseoURL string `json:"paseoUrl,omitempty"`
}

var paseoContainerIDRe = regexp.MustCompile(`^ctr-[0-9a-f]{12}$`)

func (s *Server) containerPaseoURL(containerID string) string {
	if s.cfg == nil || !s.cfg.PaseoExposureEnabled || s.cfg.PaseoDomainSuffix == "" || !paseoContainerIDRe.MatchString(containerID) {
		return ""
	}
	return "https://" + containerID + "." + s.cfg.PaseoDomainSuffix
}

type containerListResponse struct {
	Items         []ContainerView `json:"items"`
	NextPageToken string          `json:"next_page_token"`
}

// containerViewOf 复用详情与列表的摘要组装：agents 来自已持久化的固定组合，
// runtime 来自进程内注册表，均不做额外集群调用。
func (s *Server) containerViewOf(c environment.Container) ContainerView {
	view := ContainerView{ID: c.ID, OwnerUserID: c.OwnerUserID, RestorePending: c.DisabledRelease, CustomEnabled: c.CustomEnabled, Name: c.Name, Framework: c.Framework, Status: c.Status, FailureReason: c.FailureReason}
	if agents := containerAgents(c.K8sRefsJSON); len(agents) > 0 {
		view.Agents = agents
	}
	if s.runtimeSnap != nil {
		if snap, ok := s.runtimeSnap(c.ID); ok {
			view.Runtime = &snap
		}
	}
	return view
}

func containerAgents(refsJSON string) []string {
	if refsJSON == "" {
		return nil
	}
	refs, err := environment.ParseK8sRefs(refsJSON)
	if err != nil || refs.Combination == nil || len(refs.Combination.Agents) == 0 {
		return nil
	}
	agents := make([]string, 0, len(refs.Combination.Agents))
	for name := range refs.Combination.Agents {
		agents = append(agents, name)
	}
	sort.Strings(agents)
	return agents
}

type createContainerRequest struct {
	Name              string                              `json:"name"`
	Framework         string                              `json:"framework,omitempty"`
	Agents            []string                            `json:"agents,omitempty"`
	CustomEnabled     bool                                `json:"customEnabled,omitempty"`
	OMPConfigID       string                              `json:"ompConfigId,omitempty"`
	Resources         json.RawMessage                     `json:"resources,omitempty"`
	Config            json.RawMessage                     `json:"config,omitempty"`
	CatalogProfileID  string                              `json:"catalogProfileId,omitempty"`
	SkillTemplateID   string                              `json:"skillTemplateId,omitempty"`
	SkillConfirmation string                              `json:"skillConfirmation,omitempty"`
	GitHubConfigID    string                              `json:"githubConfigId,omitempty"`
	LarkConfigID      string                              `json:"larkConfigId,omitempty"`
	Instructions      []instructions.InstructionSelection `json:"instructions,omitempty"`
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
	container, _, err := s.creator.Submit(r.Context(), usecase.CreateRequest{
		Name: req.Name, Framework: req.Framework, Agents: req.Agents, OMPConfigID: req.OMPConfigID,
		CustomEnabled:   req.CustomEnabled,
		SkillTemplateID: req.SkillTemplateID, SkillConfirmation: req.SkillConfirmation,
		GitHubConfigID: req.GitHubConfigID,
		LarkConfigID:   req.LarkConfigID,
		Instructions:   req.Instructions,
		ResourcesJSON:  rawOrEmpty(req.Resources), ConfigJSON: rawOrEmpty(req.Config), CatalogProfileID: req.CatalogProfileID, IdempotencyKey: key, RequestHash: hash,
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
	value := map[string]any{"name": req.Name}
	if req.Framework != "" {
		value["framework"] = req.Framework
	}
	if len(req.Agents) > 0 {
		value["agents"] = req.Agents
	}
	if req.CustomEnabled {
		value["customEnabled"] = true
	}
	if req.OMPConfigID != "" {
		value["ompConfigId"] = req.OMPConfigID
	}
	if req.GitHubConfigID != "" {
		value["githubConfigId"] = req.GitHubConfigID
	}
	if req.LarkConfigID != "" {
		value["larkConfigId"] = req.LarkConfigID
	}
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
	if req.SkillTemplateID != "" {
		value["skillTemplateId"] = req.SkillTemplateID
	}
	if req.SkillConfirmation != "" {
		value["skillConfirmation"] = req.SkillConfirmation
	}
	if len(req.Instructions) > 0 {
		value["instructions"] = req.Instructions
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(canonical)), nil
}

func (s *Server) handleListContainers(w http.ResponseWriter, r *http.Request) {
	pageSize := environment.DefaultContainerPageSize
	if raw := r.URL.Query().Get("page_size"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > environment.MaxContainerPageSize {
			writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "page_size must be between 1 and 100")
			return
		}
		pageSize = parsed
	}
	query := r.URL.Query()
	search := strings.TrimSpace(query.Get("q"))
	if len(search) > 200 {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "q must be at most 200 characters")
		return
	}
	status := strings.TrimSpace(query.Get("status"))
	if status != "" && !environment.IsValidContainerStatus(status) {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid status filter")
		return
	}
	agent := strings.TrimSpace(query.Get("agent"))
	if len(agent) > 64 {
		writeAPIError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid agent filter")
		return
	}
	page, err := s.containers.ListContainersPageFiltered(r.Context(), environment.ContainerListFilter{
		Query: search, Status: status, Agent: agent,
	}, query.Get("page_token"), pageSize)
	if err != nil {
		if errors.Is(err, apperr.ErrInvalid) {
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
		views = append(views, s.containerViewOf(c))
	}
	if err := s.populateOwnerUsernames(r, views); err != nil {
		writeAccountError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, containerListResponse{Items: views, NextPageToken: page.NextPageToken})
}

func (s *Server) populateOwnerUsernames(r *http.Request, views []ContainerView) error {
	actor := currentAccount(r)
	needLookup := false
	for i := range views {
		if views[i].OwnerUserID == "" {
			continue
		}
		if views[i].OwnerUserID == actor.ID {
			views[i].OwnerUsername = actor.Username
		} else {
			needLookup = true
		}
	}
	if !needLookup || !actor.Admin || s.accounts == nil {
		return nil
	}
	users, err := s.accounts.List(r.Context(), actor.ID)
	if err != nil {
		return err
	}
	byID := make(map[string]string, len(users))
	for _, u := range users {
		byID[u.ID] = u.Username
	}
	for i := range views {
		if views[i].OwnerUsername == "" && views[i].OwnerUserID != "" {
			views[i].OwnerUsername = byID[views[i].OwnerUserID]
		}
	}
	return nil
}

func (s *Server) handleGetContainer(w http.ResponseWriter, r *http.Request) {
	c, err := s.containers.GetContainer(r.Context(), r.PathValue("containerID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	views := [1]ContainerView{s.containerViewOf(c)}
	if err := s.populateOwnerUsernames(r, views[:]); err != nil {
		writeAccountError(w, err)
		return
	}
	detail := ContainerDetailView{
		ContainerView: views[0],
		Version:       c.DesiredRevision,
		PaseoURL:      s.containerPaseoURL(c.ID),
	}
	if c.K8sRefsJSON != "" {
		refs, err := environment.ParseK8sRefs(c.K8sRefsJSON)
		if err != nil {
			writeMappedAPIError(w, err)
			return
		}
		detail.Resident = &refs
	}
	if applied, found, err := s.catalog.GetAppliedOMPConfig(r.Context(), c.ID); err != nil {
		writeMappedAPIError(w, err)
		return
	} else if found {
		detail.OMP = &AppliedOMPView{ConfigID: applied.ConfigID, Version: applied.Version, ConfigSHA256: applied.ConfigSHA256, ModelsSHA256: applied.ModelsSHA256, AppliedAt: applied.AppliedAt}
	}
	selected, err := s.connections.ContainerGitHubConfig(r.Context(), c.ID)
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	if selected != "" {
		if s.github == nil {
			writeConnectionError(w, connections.ErrUnavailable)
			return
		}
		status, err := s.github.Status(r.Context(), selected)
		if err != nil {
			writeConnectionError(w, err)
			return
		}
		detail.GitHub = &status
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
	if !agentconfig.IsJSONObject(req.Config) {
		writeAPIError(w, http.StatusUnprocessableEntity, "CONFIG_INVALID", "configuration is invalid")
		return
	}
	version, err := s.lifecycle.UpdateConfig(r.Context(), r.PathValue("containerID"), *req.Version, environment.DesiredConfig(req.Config))
	if err != nil {
		if errors.Is(err, apperr.ErrInvalid) {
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

// ---- Container logs ----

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
	container, err := s.containers.GetContainer(r.Context(), r.PathValue("containerID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	var refs environment.K8sRefs
	if container.K8sRefsJSON != "" {
		refs, err = environment.ParseK8sRefs(container.K8sRefsJSON)
		if err != nil {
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

// ---- Container config ----

type containerConfigView struct {
	Version int64           `json:"version"`
	Config  json.RawMessage `json:"config"`
}

func (s *Server) handleGetContainerConfig(w http.ResponseWriter, r *http.Request) {
	cfg, version, err := s.containers.GetDesiredConfig(r.Context(), r.PathValue("containerID"))
	if err != nil {
		writeMappedAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, containerConfigView{Version: version, Config: json.RawMessage(cfg)})
}

// operationIDQuery 解析可选 operationId；重复或空值视为非法请求。
func operationIDQuery(r *http.Request) (string, bool) {
	values, given := r.URL.Query()["operationId"]
	if !given {
		return "", true
	}
	if len(values) != 1 {
		return "", false
	}
	id := strings.TrimSpace(values[0])
	if id == "" || len(id) > 128 {
		return "", false
	}
	return id, true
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

func (s *Server) recordAudit(ctx context.Context, action, target string, detail any) {
	actor := accounts.ActorID(ctx)
	// Global management routes authenticate without a private business Access.
	if user, ok := ctx.Value(accountContextKey{}).(accounts.User); ok {
		actor = user.ID
	}
	// 审计记录描述已经发生的副作用，不能绑定到客户端请求的生命周期。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	raw, err := json.Marshal(detail)
	if err != nil {
		s.logAuditError(action, err)
		return
	}
	err = s.audit.AppendAuditLog(ctx, &audit.AuditLog{
		ID: "audit-" + newTraceID(), Who: actor, Action: action, Target: target, DetailJSON: string(raw),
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

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	return decodeLimitedJSON(w, r, dst, maxJSONBodyBytes)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
