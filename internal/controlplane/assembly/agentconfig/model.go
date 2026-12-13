package agentconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	secretpolicy "github.com/lorelum/agent-platform/internal/controlplane/support/secretpolicy"
	"regexp"
	"strings"
)

type CatalogProfile struct {
	ID        string `json:"id"`
	Framework string `json:"framework"`
	Name      string `json:"name"`
	DataJSON  string `json:"data_json"`
	UpdatedAt string `json:"updated_at"`
	// UpstreamAlias 引用网关 Secret 的预置上游组（ADR 0010）；空串 = 未关联。
	// 只存名字，凭据始终只在 Secret。
	UpstreamAlias string `json:"upstream_alias"`
}

func ValidateCatalogProfile(profile *CatalogProfile) error {
	if profile == nil {
		return errors.New("storage: nil catalog profile")
	}
	if strings.TrimSpace(profile.ID) == "" || strings.TrimSpace(profile.Framework) == "" || strings.TrimSpace(profile.Name) == "" {
		return fmt.Errorf("%w: catalog profile id, framework and name are required", apperr.ErrInvalid)
	}
	if profile.DataJSON == "" {
		return fmt.Errorf("%w: catalog profile data is required", apperr.ErrInvalid)
	}
	if err := secretpolicy.ValidateJSONContent([]byte(profile.DataJSON)); err != nil {
		return fmt.Errorf("validate catalog profile: %w", err)
	}
	if !IsJSONObject([]byte(profile.DataJSON)) {
		return fmt.Errorf("%w: catalog profile data must be a JSON object", apperr.ErrInvalid)
	}
	if profile.UpstreamAlias != "" && !IsValidUpstreamAlias(profile.UpstreamAlias) {
		return fmt.Errorf("%w: upstreamAlias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)", apperr.ErrInvalid)
	}
	return nil
}

// IsValidUpstreamAlias 校验预置上游组别名：与 ADR 0010 的 Secret 键形状一致
// （小写字母/数字/中划线，首尾非中划线，<=63）——它将被拼进
// upstream-<alias>-base-url 键名，形状不合规即拒。
func IsValidUpstreamAlias(alias string) bool {
	if alias == "" || len(alias) > 63 {
		return false
	}
	for i, r := range alias {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '-':
			if i == 0 || i == len(alias)-1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// IsJSONObject reports whether raw is a valid JSON object.
func IsJSONObject(raw []byte) bool {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	_, ok := value.(map[string]any)
	return ok
}

type CatalogActivationRecord struct {
	Action     string
	DetailJSON string
	CreatedAt  string
}

type OMPConfig struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ConfigYAML string `json:"config_yaml"`
	ModelsYAML string `json:"models_yaml"`
	Version    int64  `json:"version"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

// AppliedOMPConfig is the immutable content snapshot fixed for one instance.
// Plaintext models content is never stored here.
type AppliedOMPConfig struct {
	ContainerID  string `json:"container_id"`
	ConfigID     string `json:"config_id"`
	Version      int64  `json:"version"`
	ConfigYAML   string `json:"config_yaml"`
	ModelsYAML   string `json:"models_yaml"`
	ConfigSHA256 string `json:"config_sha256"`
	ModelsSHA256 string `json:"models_sha256"`
	AppliedAt    string `json:"applied_at"`
}

// AppliedOMPInput is the exact accepted snapshot passed into create/update
// transactions. Hashes cover the exact projected bytes (models plaintext).
type AppliedOMPInput struct {
	ConfigID     string
	Version      int64
	ConfigYAML   string
	ModelsYAML   string
	ConfigSHA256 string
	ModelsSHA256 string
}

const (
	maxOMPYAMLBytes = 512 << 10
	maxOMPNameLen   = 256
)

var (
	ompConfigIDRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,47}[a-z0-9])?$`)
	sha256HexRe   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidateOMPConfigID enforces the DNS-label shape used to derive Secret names.
func ValidateOMPConfigID(id string) error {
	if !ompConfigIDRe.MatchString(id) {
		return fmt.Errorf("%w: OMP config id must match ^[a-z0-9]([a-z0-9-]{0,47}[a-z0-9])?$", apperr.ErrInvalid)
	}
	return nil
}

func validateOMPYAML(what, raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("%w: %s is empty", apperr.ErrInvalid, what)
	}
	if len(raw) > maxOMPYAMLBytes {
		return fmt.Errorf("%w: %s exceeds %d bytes", apperr.ErrInvalid, what, maxOMPYAMLBytes)
	}
	if strings.ContainsRune(raw, 0) {
		return fmt.Errorf("%w: %s contains NUL", apperr.ErrInvalid, what)
	}
	return nil
}

func ValidateOMPConfig(profile *OMPConfig) error {
	if profile == nil {
		return fmt.Errorf("%w: nil OMP config", apperr.ErrInvalid)
	}
	if err := ValidateOMPConfigID(profile.ID); err != nil {
		return err
	}
	if strings.TrimSpace(profile.Name) == "" || len(profile.Name) > maxOMPNameLen {
		return fmt.Errorf("%w: OMP config name is empty or too long", apperr.ErrInvalid)
	}
	if err := validateOMPYAML("config.yml", profile.ConfigYAML); err != nil {
		return err
	}
	return validateOMPYAML("models.yml", profile.ModelsYAML)
}

func ValidateAppliedOMP(input *AppliedOMPInput) error {
	if input == nil {
		return nil
	}
	if err := ValidateOMPConfigID(input.ConfigID); err != nil {
		return err
	}
	if input.Version < 1 {
		return fmt.Errorf("%w: applied OMP version must be positive", apperr.ErrInvalid)
	}
	if err := validateOMPYAML("config.yml", input.ConfigYAML); err != nil {
		return err
	}
	if err := validateOMPYAML("models.yml", input.ModelsYAML); err != nil {
		return err
	}
	if !sha256HexRe.MatchString(input.ConfigSHA256) || !sha256HexRe.MatchString(input.ModelsSHA256) {
		return fmt.Errorf("%w: applied OMP hashes must be lowercase SHA-256 hex", apperr.ErrInvalid)
	}
	return nil
}

// HashOMPContent returns the lowercase SHA-256 of exact bytes.
func HashOMPContent(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

const (
	CatalogAcceptedAction  = "container.catalog.accepted"
	CatalogActivatedAction = "container.catalog.activated"
	CatalogFailedAction    = "container.catalog.failed"
	OMPAcceptedAction      = "container.omp.accepted"
	OMPActivatedAction     = "container.omp.activated"
	OMPFailedAction        = "container.omp.failed"
)
