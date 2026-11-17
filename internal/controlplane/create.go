package controlplane

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/environment"
)

// Creator coordinates acceptance across environment and assembly owners.
// The only create mutex remains here; environment owns per-environment operations.
type Creator struct {
	environment          *environment.Service
	store                CreationStore
	omp                  *agentconfig.Service
	github               *connections.Service
	lark                 *connections.LarkService
	skills               *skills.Application
	instructions         *instructions.Application
	mcp                  *mcp.Service
	agentconfig          *agentconfig.Application
	responsesUpstream    func(context.Context) (string, error)
	residentRelease      func(context.Context, string) (environment.ResidentRelease, error)
	paseoExposureEnabled bool
	paseoDomainSuffix    string
	createMu             sync.Mutex
	maxContainers        int
}

type CreationStore interface {
	ListContainers(context.Context) ([]environment.Container, error)
	AcceptanceStore
	GetContainer(context.Context, string) (environment.Container, error)
	GetContainerByIdempotencyKey(context.Context, string) (environment.Container, error)
	GetCatalogProfile(context.Context, string) (agentconfig.CatalogProfile, error)
	GetAppliedOMPConfig(context.Context, string) (agentconfig.AppliedOMPConfig, bool, error)
	ContainerGitHubConfig(context.Context, string) (string, error)
	GetGitHubConfig(context.Context, string) (connections.GitHubConfig, error)
	SetResidentCandidate(context.Context, environment.ResidentCombination) error
}

func NewCreator(store CreationStore, env *environment.Service, config *agentconfig.Application, maxContainers int) *Creator {
	if maxContainers <= 0 {
		maxContainers = 10
	}
	c := &Creator{store: store, environment: env, maxContainers: maxContainers, agentconfig: config}
	env.SetProjectionProvider(c)
	env.SetPostReady(c.PostReady)
	return c
}
func (c *Creator) SetOMPConfigService(s *agentconfig.Service) {
	c.omp = s
}
func (c *Creator) SetGitHubConfigService(s *connections.Service)          { c.github = s }
func (c *Creator) SetLarkService(s *connections.LarkService)              { c.lark = s }
func (c *Creator) SetSkillsApplication(s *skills.Application)             { c.skills = s }
func (c *Creator) SetInstructionsApplication(s *instructions.Application) { c.instructions = s }
func (c *Creator) SetMCPService(s *mcp.Service)                           { c.mcp = s }
func (c *Creator) SetResponsesUpstream(read func(context.Context) (string, error)) {
	c.responsesUpstream = read
}
func (c *Creator) SetPaseoProjection(enabled bool, suffix string) {
	c.paseoExposureEnabled = enabled
	c.paseoDomainSuffix = suffix
}
func (c *Creator) PostReady(ctx context.Context, id string) {
	if c.skills != nil {
		c.skills.CheckInitialSkills(ctx, id)
	}
	if c.instructions != nil {
		c.instructions.CheckInitialInstructions(ctx, id)
	}
	if c.mcp != nil {
		c.mcp.ObserveInitial(ctx, id)
	}
}
func containsAgent(agents []string, name string) bool {
	for _, agent := range agents {
		if agent == name {
			return true
		}
	}
	return false
}
func defaultResourcesJSON() string {
	return fmt.Sprintf(`{"requests":{"cpu":%q,"memory":%q},"limits":{"cpu":%q,"memory":%q}}`, environment.DefaultCPURequest, environment.DefaultMemoryRequest, environment.DefaultCPULimit, environment.DefaultMemoryLimit)
}
func newContainerID() (string, error) {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate container id: %w", err)
	}
	return "ctr-" + hex.EncodeToString(raw[:]), nil
}

// CreateRequest 是 HTTP 层解码后的创建请求。JSON 原文由调用方先规范化并
// 计算 request hash，lifecycle 不接触 HTTP 类型。
type CreateRequest struct {
	Name              string
	Framework         string
	Agents            []string
	OMPConfigID       string
	ResourcesJSON     string
	ConfigJSON        string
	CatalogProfileID  string
	IdempotencyKey    string
	RequestHash       string
	SkillTemplateID   string
	SkillConfirmation string
	GitHubConfigID    string
	LarkConfigID      string
	Instructions      []instructions.InstructionSelection
	MCP               []mcp.Selection
}

// Submit 原子登记容器后启动后台供给流程。返回 replay=true 表示幂等重放。
func (c *Creator) Submit(ctx context.Context, req CreateRequest) (environment.Container, bool, error) {
	if c.store == nil {
		return environment.Container{}, false, errors.New("lifecycle: nil storage")
	}
	if strings.HasPrefix(req.SkillTemplateID, "public-") {
		return environment.Container{}, false, apperr.ErrInvalid
	}
	for _, selection := range req.Instructions {
		if strings.HasPrefix(selection.ConfigID, "public-") {
			return environment.Container{}, false, apperr.ErrInvalid
		}
	}
	for _, selection := range req.MCP {
		if strings.HasPrefix(selection.SourceID, "public-") {
			return environment.Container{}, false, apperr.ErrInvalid
		}
	}
	if req.IdempotencyKey != "" {
		existing, err := c.store.GetContainerByIdempotencyKey(ctx, req.IdempotencyKey)
		if err == nil {
			if existing.CreateRequestHash != req.RequestHash {
				return environment.Container{}, false, fmt.Errorf("idempotency key reused: %w", apperr.ErrConflict)
			}
			return existing, true, nil
		}
		if !errors.Is(err, apperr.ErrNotFound) {
			return environment.Container{}, false, err
		}
	}
	c.createMu.Lock()
	defer c.createMu.Unlock()
	if req.IdempotencyKey != "" {
		// Re-check under the acceptance lock: a concurrent identical submission
		// must replay before this call copies any credential material.
		if existing, err := c.store.GetContainerByIdempotencyKey(ctx, req.IdempotencyKey); err == nil {
			if existing.CreateRequestHash != req.RequestHash {
				return environment.Container{}, false, fmt.Errorf("idempotency key reused: %w", apperr.ErrConflict)
			}
			return existing, true, nil
		} else if !errors.Is(err, apperr.ErrNotFound) {
			return environment.Container{}, false, err
		}
	}
	if !c.environment.Available() {
		return environment.Container{}, false, environment.ErrOperatorUnavailable
	}
	if req.Name == "" || len(req.Name) > 256 {
		return environment.Container{}, false, fmt.Errorf("invalid container name: %w", apperr.ErrInvalid)
	}
	agents, framework, err := c.environment.ResolveAgents(req.Agents, req.Framework)
	if err != nil {
		return environment.Container{}, false, err
	}
	if strings.TrimSpace(req.GitHubConfigID) == "" {
		return environment.Container{}, false, fmt.Errorf("githubConfigId is required: %w", apperr.ErrInvalid)
	}
	if containsAgent(agents, "codex") && strings.TrimSpace(req.CatalogProfileID) == "" {
		return environment.Container{}, false, fmt.Errorf("catalogProfileId is required for Codex: %w", apperr.ErrInvalid)
	}
	if req.ResourcesJSON == "" {
		req.ResourcesJSON = defaultResourcesJSON()
	}
	resources, err := environment.ParseResourceSpec([]byte(req.ResourcesJSON))
	if err != nil {
		return environment.Container{}, false, err
	}
	if resources.Requests.CPU == "" || resources.Requests.Memory == "" || resources.Limits.CPU == "" || resources.Limits.Memory == "" {
		return environment.Container{}, false, fmt.Errorf("resource requests and limits are required: %w", apperr.ErrInvalid)
	}
	if req.ConfigJSON == "" {
		req.ConfigJSON = "{}"
	}
	if _, err := environment.ParseDesiredConfig([]byte(req.ConfigJSON)); err != nil {
		return environment.Container{}, false, err
	}
	var catalogUpstreamAlias string
	if req.CatalogProfileID != "" {
		if !containsAgent(agents, "codex") {
			return environment.Container{}, false, fmt.Errorf("catalog profile requires the codex agent: %w", apperr.ErrInvalid)
		}
		profile, err := c.store.GetCatalogProfile(ctx, req.CatalogProfileID)
		if err != nil {
			return environment.Container{}, false, err
		}
		// 渲染级校验前移（#111 / review #112 F1 全深度）：坏 data_json 在绑定
		// 时即拒绝，不留到 provision/reconcile 才爆。
		if err := agentconfig.ValidateCatalogBinding("codex", profile); err != nil {
			return environment.Container{}, false, err
		}
		if c.responsesUpstream == nil {
			return environment.Container{}, false, errors.New("Responses upstream reader unavailable")
		}
		alias, err := c.responsesUpstream(ctx)
		if err != nil {
			return environment.Container{}, false, fmt.Errorf("read Responses upstream: %w", err)
		}
		if alias == "" || profile.UpstreamAlias != alias {
			return environment.Container{}, false, fmt.Errorf("catalog profile must match the active Responses upstream: %w", apperr.ErrConflict)
		}
		catalogUpstreamAlias = alias
	}
	if c.github == nil {
		return environment.Container{}, false, connections.ErrUnavailable
	}
	if _, err := c.github.Resolve(ctx, req.GitHubConfigID); err != nil {
		return environment.Container{}, false, err
	}
	if req.LarkConfigID != "" {
		if c.lark == nil {
			return environment.Container{}, false, connections.ErrLarkUnavailable
		}
		if _, err := c.lark.Resolve(ctx, req.LarkConfigID); err != nil {
			return environment.Container{}, false, err
		}
	}
	var ompSnapshot agentconfig.Snapshot
	var ompInput *agentconfig.AppliedOMPInput
	if containsAgent(agents, "omp") {
		if strings.TrimSpace(req.OMPConfigID) == "" {
			return environment.Container{}, false, fmt.Errorf("agents includes OMP but ompConfigId is missing: %w", apperr.ErrInvalid)
		}
		if c.omp == nil {
			return environment.Container{}, false, agentconfig.ErrSecretsUnavailable
		}
		ompSnapshot, err = c.omp.Resolve(ctx, req.OMPConfigID)
		if err != nil {
			return environment.Container{}, false, err
		}
		ompInput = appliedInputOf(ompSnapshot)
	} else if strings.TrimSpace(req.OMPConfigID) != "" {
		return environment.Container{}, false, fmt.Errorf("ompConfigId supplied without the OMP agent: %w", apperr.ErrInvalid)
	}
	initialInstructions, err := c.instructions.PrepareInitialInstructions(ctx, req.Instructions, agents)
	if err != nil {
		return environment.Container{}, false, err
	}

	var created environment.Container
	var replay bool
	for attempt := 0; attempt < 2; attempt++ {
		id, genErr := newContainerID()
		if genErr != nil {
			return environment.Container{}, false, genErr
		}
		var secretCreated bool
		if ompInput != nil {
			secretCreated, err = c.omp.EnsureInstanceModels(ctx, id, ompSnapshot.RealModelsYAML)
			if err != nil {
				return environment.Container{}, false, err
			}
		}
		initialSkills, initialErr := c.skills.PrepareInitialSkills(ctx, req.SkillTemplateID, req.SkillConfirmation)
		if initialErr != nil {
			if cleanupErr := c.cleanupOMPSecret(ctx, id, secretCreated); cleanupErr != nil {
				return environment.Container{}, false, errors.Join(initialErr, cleanupErr)
			}
			return environment.Container{}, false, initialErr
		}
		var initialMCP *mcp.State
		if len(req.MCP) > 0 {
			if c.mcp == nil {
				return environment.Container{}, false, errors.Join(apperr.ErrConflict, c.cleanupOMPSecret(ctx, id, secretCreated))
			}
			initialMCP, err = c.mcp.PrepareInitial(ctx, id, req.MCP, agents)
			if err != nil {
				return environment.Container{}, false, errors.Join(err, c.cleanupOMPSecret(ctx, id, secretCreated))
			}
		}
		container := &CreateEnvironmentInput{Container: environment.Container{ID: id, Name: req.Name, Framework: framework, Status: "creating", ResourcesJSON: req.ResourcesJSON, ConfigJSON: req.ConfigJSON, CatalogProfileID: req.CatalogProfileID, DesiredRevision: 0}, ResidentAgents: agents, OMPConfig: ompInput}
		container.InitialSkills = initialSkills
		container.GitHubConfigID = req.GitHubConfigID
		container.LarkConfigID = req.LarkConfigID
		container.CatalogUpstreamAlias = catalogUpstreamAlias
		container.InitialInstructions = initialInstructions
		container.InitialMCP = initialMCP
		created, replay, err = c.store.CreateContainerIdempotent(ctx, container, req.IdempotencyKey, req.RequestHash, c.maxContainers)
		if initialMCP != nil && (err != nil || replay) {
			if _, existsErr := c.store.GetContainer(ctx, id); errors.Is(existsErr, apperr.ErrNotFound) {
				if cleanupErr := c.mcp.CleanupInitial(context.WithoutCancel(ctx), id); cleanupErr != nil {
					return environment.Container{}, replay, errors.Join(err, cleanupErr, c.cleanupOMPSecret(ctx, id, secretCreated))
				}
			} else if existsErr != nil {
				return environment.Container{}, replay, errors.Join(err, existsErr, c.cleanupOMPSecret(ctx, id, secretCreated))
			}
		}
		if err == nil || replay {
			if replay {
				if cleanupErr := c.cleanupOMPSecret(ctx, id, secretCreated); cleanupErr != nil {
					return environment.Container{}, replay, cleanupErr
				}
			}
			break
		}
		if cleanupErr := c.cleanupOMPSecret(ctx, id, secretCreated); cleanupErr != nil {
			return environment.Container{}, false, errors.Join(err, cleanupErr)
		}
		// 只有确认生成的 ID 已被占用时才重试；name/idempotency 冲突不能靠换 ID 解决。
		if !errors.Is(err, apperr.ErrConflict) {
			return environment.Container{}, false, err
		}
		if _, lookupErr := c.store.GetContainer(ctx, id); !errors.Is(lookupErr, apperr.ErrNotFound) && attempt == 0 {
			continue
		}
		return environment.Container{}, false, err
	}
	if err != nil {
		return environment.Container{}, false, err
	}
	if replay {
		return created, true, nil
	}
	c.environment.AuditFor(ctx, "container.create.accepted", "container:"+created.ID, map[string]any{"request_hash": req.RequestHash, "agents": agents})
	c.environment.StartProvision(created)
	return created, false, nil
}

func appliedInputOf(snapshot agentconfig.Snapshot) *agentconfig.AppliedOMPInput {
	return &agentconfig.AppliedOMPInput{
		ConfigID:     snapshot.ConfigID,
		Version:      snapshot.Version,
		ConfigYAML:   snapshot.ConfigYAML,
		ModelsYAML:   snapshot.ModelsYAML,
		ConfigSHA256: snapshot.ConfigSHA256,
		ModelsSHA256: snapshot.ModelsSHA256,
	}
}

// cleanupOMPSecret removes only a Secret this call created for an id that never
// gained a container row (never touches an existing instance's Secret).
func (c *Creator) cleanupOMPSecret(ctx context.Context, containerID string, created bool) error {
	if !created || c.omp == nil {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := c.store.GetContainer(cleanupCtx, containerID); err == nil {
		return nil
	} else if !errors.Is(err, apperr.ErrNotFound) {
		return fmt.Errorf("check container before OMP Secret cleanup: %w", err)
	}
	if err := c.omp.DeleteInstanceModels(cleanupCtx, containerID); err != nil {
		return fmt.Errorf("clean up unaccepted OMP models Secret: %w", err)
	}
	return nil
}
