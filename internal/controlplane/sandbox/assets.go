package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/support/secretpolicy"
)

const DefaultWorkdir = "/work/workspace"

var (
	ErrAssetConflict  = errors.New("sandbox asset name or revision conflict")
	ErrDaemonNotReady = errors.New("sandbox daemon image is not configured")

	pinnedDigestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// ManagedDaemon is the admin representation of the platform-wide pinned daemon image.
type ManagedDaemon struct {
	ImageDigest *string `json:"imageDigest"`
	Revision    int64   `json:"revision"`
}

// ManagedTemplate is the admin representation of a platform-managed Sandbox template.
type ManagedTemplate struct {
	Name            string            `json:"name"`
	Platform        string            `json:"platform"`
	ImageDigest     string            `json:"imageDigest"`
	UID             int64             `json:"uid"`
	GID             int64             `json:"gid"`
	DefaultWorkdir  string            `json:"defaultWorkdir"`
	DefaultNetwork  string            `json:"defaultNetwork"`
	ResourceProfile string            `json:"resourceProfile"`
	DefaultEnv      map[string]string `json:"defaultEnv"`
	Enabled         bool              `json:"enabled"`
	Revision        int64             `json:"revision"`
}

// TemplatePatch holds partial updates applied atomically against a specific revision.
type TemplatePatch struct {
	Revision        int64
	Platform        *string
	ImageDigest     *string
	UID             *int64
	GID             *int64
	DefaultWorkdir  *string
	DefaultNetwork  *string
	ResourceProfile *string
	DefaultEnv      *map[string]string
	Enabled         *bool
}

// HasChanges reports whether at least one mutable template field is set.
func (p TemplatePatch) HasChanges() bool {
	return p.Platform != nil || p.ImageDigest != nil || p.UID != nil || p.GID != nil ||
		p.DefaultWorkdir != nil || p.DefaultNetwork != nil || p.ResourceProfile != nil ||
		p.DefaultEnv != nil || p.Enabled != nil
}

// ValidatePinnedDigest enforces a canonical repository@sha256:<64-lower-hex> reference without tags.
func ValidatePinnedDigest(raw, label string) error {
	ref, err := name.NewDigest(raw, name.StrictValidation)
	if err != nil || ref.Name() != raw || !pinnedDigestRe.MatchString(ref.DigestStr()) {
		return invalidArg(label + " must be a canonical repository@sha256:<64-lower-hex> digest reference")
	}
	return nil
}

// ValidateWorkdir ensures defaultWorkdir is /work/workspace or a clean subpath beneath it.
func ValidateWorkdir(w string) error {
	cwd, err := daemonv1.NormalizeExecCwd(w)
	if err != nil || cwd != w || (w != DefaultWorkdir && !strings.HasPrefix(w, DefaultWorkdir+"/")) {
		return invalidArg("defaultWorkdir must be /work/workspace or a clean subpath beneath it")
	}
	return nil
}

// ValidateDefaultEnv enforces A5 env rules (reserved keys, limits, UTF-8) and blocks credentials.
func ValidateDefaultEnv(env map[string]string) error {
	if err := daemonv1.ValidateExecEnv(env); err != nil {
		return invalidArg("defaultEnv invalid: " + err.Error())
	}
	if len(env) == 0 {
		return nil
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return invalidArg("defaultEnv invalid")
	}
	if err := secretpolicy.ValidateJSONContent(raw); err != nil {
		return invalidArg("defaultEnv must not contain sensitive keys or credential values")
	}
	return nil
}

// Validate checks all template invariants shared by creation, update, and storage reads.
func (t ManagedTemplate) Validate() error {
	if !ValidName(t.Name) {
		return invalidArg("invalid template name")
	}
	if t.Platform != PlatformLinuxAMD64 {
		return invalidArg("platform must be " + PlatformLinuxAMD64)
	}
	if err := ValidatePinnedDigest(t.ImageDigest, "imageDigest"); err != nil {
		return err
	}
	if t.UID <= 0 || t.GID <= 0 {
		return invalidArg("uid and gid must be positive non-root integers")
	}
	if err := ValidateWorkdir(t.DefaultWorkdir); err != nil {
		return err
	}
	if !daemonv1.IsValidNetwork(t.DefaultNetwork) {
		return invalidArg("invalid defaultNetwork")
	}
	if t.ResourceProfile != ResourceProfileStandard {
		return invalidArg("resourceProfile must be " + ResourceProfileStandard)
	}
	return ValidateDefaultEnv(t.DefaultEnv)
}

// Apply returns a copy of t with non-nil patch fields applied (whole replacement for DefaultEnv).
func (t ManagedTemplate) Apply(p TemplatePatch) ManagedTemplate {
	next := t
	next.DefaultEnv = cloneStringMap(t.DefaultEnv)
	if p.Platform != nil {
		next.Platform = *p.Platform
	}
	if p.ImageDigest != nil {
		next.ImageDigest = *p.ImageDigest
	}
	if p.UID != nil {
		next.UID = *p.UID
	}
	if p.GID != nil {
		next.GID = *p.GID
	}
	if p.DefaultWorkdir != nil {
		next.DefaultWorkdir = *p.DefaultWorkdir
	}
	if p.DefaultNetwork != nil {
		next.DefaultNetwork = *p.DefaultNetwork
	}
	if p.ResourceProfile != nil {
		next.ResourceProfile = *p.ResourceProfile
	}
	if p.DefaultEnv != nil {
		next.DefaultEnv = cloneStringMap(*p.DefaultEnv)
	}
	if p.Enabled != nil {
		next.Enabled = *p.Enabled
	}
	return next
}

// ToSpec assembles the caller-facing TemplateSpec with the active unified daemon digest.
func (t ManagedTemplate) ToSpec(daemonImageDigest string) TemplateSpec {
	return TemplateSpec{
		Name:              t.Name,
		Platform:          t.Platform,
		ImageDigest:       t.ImageDigest,
		DaemonImageDigest: daemonImageDigest,
		UID:               t.UID,
		GID:               t.GID,
		DefaultWorkdir:    t.DefaultWorkdir,
		DefaultNetwork:    t.DefaultNetwork,
		ResourceProfile:   t.ResourceProfile,
		DefaultEnv:        cloneStringMap(t.DefaultEnv),
	}
}

func (s *Service) GetDaemon(ctx context.Context) (ManagedDaemon, error) {
	return s.store.GetSandboxDaemon(ctx)
}

func (s *Service) PutDaemon(ctx context.Context, imageDigest string, revision int64) (ManagedDaemon, error) {
	if revision < 0 {
		return ManagedDaemon{}, invalidArg("non-negative revision required")
	}
	if err := ValidatePinnedDigest(imageDigest, "imageDigest"); err != nil {
		return ManagedDaemon{}, err
	}
	return s.store.PutSandboxDaemon(ctx, imageDigest, revision)
}

func (s *Service) ListManagedTemplates(ctx context.Context) ([]ManagedTemplate, error) {
	return s.store.ListManagedSandboxTemplates(ctx)
}

func (s *Service) GetManagedTemplate(ctx context.Context, name string) (ManagedTemplate, error) {
	return s.store.GetManagedSandboxTemplate(ctx, name)
}

func (s *Service) CreateManagedTemplate(ctx context.Context, tmpl ManagedTemplate) (ManagedTemplate, error) {
	tmpl.DefaultEnv = cloneStringMap(tmpl.DefaultEnv)
	if err := tmpl.Validate(); err != nil {
		return ManagedTemplate{}, err
	}
	return s.store.CreateSandboxTemplate(ctx, tmpl)
}

func (s *Service) UpdateManagedTemplate(ctx context.Context, name string, patch TemplatePatch) (ManagedTemplate, error) {
	if patch.Revision < 1 || !patch.HasChanges() {
		return ManagedTemplate{}, invalidArg("positive revision and at least one field are required")
	}
	return s.store.UpdateSandboxTemplate(ctx, name, patch)
}
