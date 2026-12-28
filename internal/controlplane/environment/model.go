package environment

import (
	"encoding/json"
	"errors"
	"fmt"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	secretpolicy "github.com/lorelum/agent-platform/internal/controlplane/support/secretpolicy"
	"github.com/lorelum/agent-platform/internal/controlplane/support/workerimage"
	"strings"
)

const (
	DefaultContainerPageSize = 50
	MaxContainerPageSize     = 100
	ManagedGHVersion         = "2.97.0"
	StorageLayoutLegacy      = ""
	StorageLayoutV2          = "2"
)

const (
	FailureReasonImagePullBackoff   = "image_pull_backoff"
	FailureReasonQuotaExceeded      = "quota_exceeded"
	FailureReasonPVCConflict        = "pvc_conflict"
	FailureReasonReadyTimeout       = "ready_timeout"
	FailureReasonObjectMissing      = "object_missing"
	FailureReasonSpecDrift          = "spec_drift"
	FailureReasonRuntimeUnavailable = "runtime_unavailable"
	FailureReasonProvisionFailed    = "provision_failed"
)

// RetryableFailureReasons 可重试失败原因唯一真源：reconciler 的判定
// （retryableFailureReason）与 RetryFailedContainer 的 CAS 共用。live 事故
// 2026-09-16：两处白名单脱节（ready_timeout 只在 reconciler 侧），重试循环
// 每轮判定可重试、CAS 0 行命中后静默返回，容器永久 failed。
var RetryableFailureReasons = []string{
	FailureReasonImagePullBackoff,
	FailureReasonQuotaExceeded,
	FailureReasonPVCConflict,
	FailureReasonProvisionFailed,
	FailureReasonRuntimeUnavailable,
	FailureReasonReadyTimeout,
}

var validFailureReasons = map[string]struct{}{
	FailureReasonImagePullBackoff:   {},
	FailureReasonQuotaExceeded:      {},
	FailureReasonPVCConflict:        {},
	FailureReasonReadyTimeout:       {},
	FailureReasonObjectMissing:      {},
	FailureReasonSpecDrift:          {},
	FailureReasonRuntimeUnavailable: {},
	FailureReasonProvisionFailed:    {},
}

type Container struct {
	OwnerUserID         string `json:"ownerUserId"`
	CatalogSnapshotJSON string `json:"-"`
	DisabledRelease     bool   `json:"disabledRelease,omitempty"`
	CustomEnabled       bool   `json:"customEnabled"`
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Framework           string `json:"framework"`
	Status              string `json:"status"`
	FailureReason       string `json:"failure_reason,omitempty"`
	ResourcesJSON       string `json:"resources_json,omitempty"`
	CatalogProfileID    string `json:"catalog_profile_id,omitempty"`
	ConfigJSON          string `json:"config_json,omitempty"`
	DesiredRevision     int64  `json:"desired_revision"`
	PaseoRevision       uint64 `json:"-"`
	K8sRefsJSON         string `json:"k8s_refs_json,omitempty"`
	IdempotencyKey      string `json:"-"`
	CreateRequestHash   string `json:"-"`
	CreatedAt           string `json:"created_at"`
	UpdatedAt           string `json:"updated_at"`
}

type K8sRefs struct {
	Deployment           string               `json:"deployment,omitempty"`
	Service              string               `json:"service,omitempty"`
	PVCs                 []string             `json:"pvcs,omitempty"`
	ConfigMap            string               `json:"configMap,omitempty"`
	SecretRefs           []string             `json:"secretRefs,omitempty"`
	Complete             bool                 `json:"complete"`
	Source               string               `json:"source,omitempty"`
	Combination          *ResidentCombination `json:"combination,omitempty"`
	VolumeClaims         map[string]string    `json:"volumeClaims,omitempty"`
	IdentitySecret       string               `json:"identitySecret,omitempty"`
	LegacyFacts          *ResidentFacts       `json:"legacyFacts,omitempty"`
	WorkerContentPending bool                 `json:"workerContentPending,omitempty"`
	// Separates the fixed delivery layout from older combinations with the same CLI version.
	LarkDeliveryVersion string `json:"larkDeliveryVersion,omitempty"`
	// StorageLayoutVersion fixes the resident storage layout at creation:
	// "" for legacy paseo-home PVC, "2" for Bridge emptyDir .paseo layout.
	StorageLayoutVersion string `json:"storageLayoutVersion,omitempty"`
}

// ValidateStorageLayoutVersion rejects unknown resident storage layouts fail-closed.
func ValidateStorageLayoutVersion(version string) error {
	switch version {
	case StorageLayoutLegacy, StorageLayoutV2:
		return nil
	default:
		return fmt.Errorf("unsupported storage layout version %q: %w", version, ErrSpecDrift)
	}
}

// ValidateStorageLayout checks both known layout version and Bridge requirement.
func (r K8sRefs) ValidateStorageLayout(bridgeEnabled bool) error {
	if err := ValidateStorageLayoutVersion(r.StorageLayoutVersion); err != nil {
		return err
	}
	if r.StorageLayoutVersion == StorageLayoutV2 && !bridgeEnabled {
		return fmt.Errorf("storage layout v2 requires Central Paseo (CONTROL_PLANE_PASEO_EXPOSURE_ENABLED): %w", apperr.ErrConflict)
	}
	return nil
}

// ParseK8sRefs decodes stored Kubernetes refs without applying lifecycle policy.
func ParseK8sRefs(raw string) (K8sRefs, error) {
	var refs K8sRefs
	err := json.Unmarshal([]byte(raw), &refs)
	return refs, err
}

// DesiredConfig 是可演进的 L3 非密钥 JSON。
type DesiredConfig json.RawMessage

func (c DesiredConfig) MarshalJSON() ([]byte, error) { return json.RawMessage(c).MarshalJSON() }
func (c *DesiredConfig) UnmarshalJSON(data []byte) error {
	return (*json.RawMessage)(c).UnmarshalJSON(data)
}

func ParseDesiredConfig(raw []byte) (DesiredConfig, error) {
	if err := secretpolicy.ValidateJSONContent(raw); err != nil {
		return nil, fmt.Errorf("%w: %v", apperr.ErrInvalid, err)
	}
	return append(DesiredConfig(nil), raw...), nil
}

// ParseResourceSpec 严格解析资源配置，拒绝未知字段和敏感字段。
func ParseResourceSpec(raw []byte) (ResourceSpec, error) {
	if err := secretpolicy.ValidateJSONContent(raw); err != nil {
		return ResourceSpec{}, fmt.Errorf("%w: %v", apperr.ErrInvalid, err)
	}
	var spec ResourceSpec
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return ResourceSpec{}, fmt.Errorf("%w: decode resource spec: %v", apperr.ErrInvalid, err)
	}
	if err := secretpolicy.EnsureJSONEOF(dec); err != nil {
		return ResourceSpec{}, fmt.Errorf("%w: %v", apperr.ErrInvalid, err)
	}
	return spec, nil
}

func ValidateResourcesJSON(raw string) error {
	if raw == "" {
		return nil
	}
	if _, err := ParseResourceSpec([]byte(raw)); err != nil {
		return fmt.Errorf("validate resources: %w", err)
	}
	return nil
}

// IsValidContainerStatus 供 HTTP 列表过滤校验，避免把未知状态当作空结果。
func IsValidContainerStatus(status string) bool {
	return ValidateContainerStatus(status) == nil
}

func ValidateContainerStatus(status string) error {
	// deleting/failed are lifecycle vocabulary reserved for M2-e; a1 stores
	// them defensively but does not implement their transition rules.
	switch status {
	case "creating", "running", "released", "deleting", "failed":
		return nil
	default:
		return fmt.Errorf("storage: invalid container status %q", status)
	}
}

func ValidateFailureReason(status, reason string) error {
	if status != "failed" {
		if reason != "" {
			return fmt.Errorf("storage: failure reason only valid for failed status")
		}
		return nil
	}
	if reason == "" {
		return fmt.Errorf("storage: failed status requires failure reason")
	}
	if _, ok := validFailureReasons[reason]; !ok {
		return fmt.Errorf("storage: invalid failure reason %q", reason)
	}
	return nil
}

type ContainerPage struct {
	Items         []Container
	NextPageToken string
}

type ContainerListFilter struct {
	// Query 对 name 与 id 做大小写不敏感子串匹配。
	Query string
	// Status 精确匹配容器状态；空值不过滤。
	Status string
	// Agent 精确匹配实例固定组合中实际存在的 agent（refs.combination.agents）。
	Agent string
}

type ResidentCombination struct {
	Base   ResidentImage            `json:"base"`
	Agents map[string]ResidentImage `json:"agents"`
	// GHVersion asserts the managed gh entry and directory projection contract
	// passed the complete-combination smoke; absent on old combinations.
	GHVersion string `json:"ghVersion,omitempty"`
	// MCPVersion asserts the Secret/memory native layout and literal OMP adapter
	// passed the complete-combination smoke; old combinations leave it absent.
	MCPVersion                  string `json:"mcpVersion,omitempty"`
	LarkVersion                 string `json:"larkVersion,omitempty"`
	PluginInstallVersion        string `json:"pluginInstallVersion,omitempty"`
	WorkerTerminalVersion       string `json:"workerTerminalVersion,omitempty"`
	WorkerSkillsVersion         string `json:"workerSkillsVersion,omitempty"`
	OMPCustomImageVolumeVersion string `json:"ompCustomImageVolumeVersion,omitempty"`
}

// ErrResidentCandidateUnavailable means the published combination cannot satisfy
// the requested agent selection or has not been registered.
var ErrResidentCandidateUnavailable = errors.New("resident candidate unavailable")

type ResidentImage struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
}

// Reference returns the pinned image tag used for resident and asset delivery.
func (image ResidentImage) Reference() string { return image.Repository + ":" + image.Tag }

// ResidentFacts records evidence, not a runnable split target. Released template
// images are deliberately distinguished from observed running images.
type ResidentFacts struct {
	Image    string `json:"image"`
	Evidence string `json:"evidence"`
}

// ValidateBridgeMode preserves legacy pins without bridge capabilities.
func (c ResidentCombination) ValidateBridgeMode(enabled bool) error {
	if !enabled && (c.WorkerTerminalVersion != "" || c.WorkerSkillsVersion != "" || c.OMPCustomImageVolumeVersion != "") {
		return fmt.Errorf("resident combination requires Central Paseo (CONTROL_PLANE_PASEO_EXPOSURE_ENABLED): %w", apperr.ErrConflict)
	}
	return nil
}

func (c ResidentCombination) Validate() error {
	if c.LarkVersion != "" && c.LarkVersion != "1.0.99" {
		return fmt.Errorf("unsupported managed Lark version: %w", workerimage.ErrInvalid)
	}
	if c.GHVersion != "" && c.GHVersion != "2.97.0" {
		return fmt.Errorf("unsupported managed gh version: %w", workerimage.ErrInvalid)
	}
	if c.MCPVersion != "" && c.MCPVersion != "1" {
		return fmt.Errorf("unsupported native MCP layout: %w", workerimage.ErrInvalid)
	}
	if c.PluginInstallVersion != "" && c.PluginInstallVersion != "1" && c.PluginInstallVersion != "2" {
		return fmt.Errorf("unsupported native Plugin install capability: %w", workerimage.ErrInvalid)
	}
	if c.WorkerTerminalVersion != "" && c.WorkerTerminalVersion != "1" {
		return fmt.Errorf("unsupported Worker terminal capability: %w", workerimage.ErrInvalid)
	}
	if c.WorkerSkillsVersion != "" && c.WorkerSkillsVersion != "1" {
		return fmt.Errorf("unsupported Worker Skills capability: %w", workerimage.ErrInvalid)
	}
	if c.OMPCustomImageVolumeVersion != "" && c.OMPCustomImageVolumeVersion != "1" {
		return fmt.Errorf("unsupported OMP custom image volume capability: %w", workerimage.ErrInvalid)
	}
	if err := workerimage.Validate(c.Base.Repository, c.Base.Tag); err != nil {
		return fmt.Errorf("resident base: %w", err)
	}
	if len(c.Agents) == 0 {
		return fmt.Errorf("resident candidate requires at least one agent asset: %w", workerimage.ErrInvalid)
	}
	for name, image := range c.Agents {
		if !IsResidentAgent(name) {
			return fmt.Errorf("resident candidate has unknown agent %q: %w", name, workerimage.ErrInvalid)
		}
		if err := workerimage.Validate(image.Repository, image.Tag); err != nil {
			return fmt.Errorf("%s asset: %w", name, err)
		}
	}
	return nil
}

// ForAgents selects one explicit target subset from the complete candidate. The
// candidate must cover every selected agent; selection never invents an image.
func (c ResidentCombination) ForAgents(agents []string) (ResidentCombination, error) {
	if len(agents) == 0 {
		return ResidentCombination{}, fmt.Errorf("resident agent selection is empty: %w", workerimage.ErrInvalid)
	}
	selected := make(map[string]ResidentImage, len(agents))
	for _, name := range agents {
		if !IsResidentAgent(name) {
			return ResidentCombination{}, fmt.Errorf("unknown resident agent %q: %w", name, workerimage.ErrInvalid)
		}
		if _, duplicate := selected[name]; duplicate {
			return ResidentCombination{}, fmt.Errorf("duplicate resident agent %q: %w", name, workerimage.ErrInvalid)
		}
		image, ok := c.Agents[name]
		if !ok {
			return ResidentCombination{}, fmt.Errorf("complete candidate lacks %s asset: %w", name, ErrResidentCandidateUnavailable)
		}
		selected[name] = image
	}
	target := c
	target.Agents = selected
	if err := target.Validate(); err != nil {
		return ResidentCombination{}, err
	}
	return target, nil
}
