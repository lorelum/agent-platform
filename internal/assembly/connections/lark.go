package connections

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/apperr"
)

const LarkVersion = "1.0.99"

var ErrLarkUnavailable = errors.New("Lark credential storage or worker runtime unavailable")

type LarkConfig struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	AppID string `json:"appId"`
	Brand string `json:"brand"`
}
type LarkView struct {
	LarkConfig
	SecretSaved    bool     `json:"secretSaved"`
	SecretRevision string   `json:"secretRevision"`
	Workers        []string `json:"workers"`
}
type LarkWrite struct {
	Name      string `json:"name"`
	AppID     string `json:"appId"`
	Brand     string `json:"brand"`
	AppSecret string `json:"appSecret,omitempty"`
}
type LarkStore interface {
	SaveLarkConfig(context.Context, LarkConfig) error
	GetLarkConfig(context.Context, string) (LarkConfig, error)
	ListLarkConfigs(context.Context) ([]LarkConfig, error)
	DeleteLarkConfig(context.Context, string) error
	LarkConfigWorkers(context.Context, string) ([]string, error)
	ContainerLarkConfig(context.Context, string) (string, error)
}
type LarkSecrets interface {
	LarkSecretRevision(context.Context, string) (string, error)
	WriteLarkSecret(context.Context, string, []byte) error
	DeleteLarkSecret(context.Context, string) error
	LarkSecretReferenced(context.Context, string) (bool, error)
}
type LarkRuntime interface {
	Call(context.Context, string, string, any) (json.RawMessage, error)
}
type LarkService struct {
	store   LarkStore
	secrets LarkSecrets
	runtime LarkRuntime
	mu      sync.Mutex
}

func NewLark(store LarkStore, secrets LarkSecrets, runtime LarkRuntime) *LarkService {
	return &LarkService{store: store, secrets: secrets, runtime: runtime}
}

var larkAppID = regexp.MustCompile(`^cli_[A-Za-z0-9]+$`)

func (s *LarkService) view(ctx context.Context, c LarkConfig) (LarkView, error) {
	workers, err := s.store.LarkConfigWorkers(ctx, c.ID)
	if err != nil {
		return LarkView{}, err
	}
	revision := ""
	if s.secrets != nil {
		revision, err = s.secrets.LarkSecretRevision(ctx, c.ID)
	}
	return LarkView{LarkConfig: c, SecretSaved: revision != "", SecretRevision: revision, Workers: workers}, err
}
func (s *LarkService) List(ctx context.Context) ([]LarkView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	configs, err := s.store.ListLarkConfigs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]LarkView, 0, len(configs))
	for _, c := range configs {
		v, err := s.view(ctx, c)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}
func (s *LarkService) Save(ctx context.Context, id string, req LarkWrite) (LarkView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.secrets == nil {
		return LarkView{}, ErrLarkUnavailable
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 256 || !larkAppID.MatchString(req.AppID) || (req.Brand != "feishu" && req.Brand != "lark") || len(req.AppSecret) > 4096 {
		return LarkView{}, fmt.Errorf("invalid Lark application fields: %w", apperr.ErrInvalid)
	}
	if id == "" {
		var b [6]byte
		if _, err := rand.Read(b[:]); err != nil {
			return LarkView{}, fmt.Errorf("Lark identifier: %w", err)
		}
		id = "lark-" + hex.EncodeToString(b[:])
		if req.AppSecret == "" {
			return LarkView{}, fmt.Errorf("appSecret required: %w", apperr.ErrInvalid)
		}
	} else {
		current, err := s.store.GetLarkConfig(ctx, id)
		if err != nil {
			return LarkView{}, err
		}
		if current.AppID != req.AppID || current.Brand != req.Brand {
			return LarkView{}, fmt.Errorf("create another configuration to change Lark application: %w", apperr.ErrConflict)
		}
	}
	c := LarkConfig{ID: id, Name: req.Name, AppID: req.AppID, Brand: req.Brand}
	// Metadata can survive a failed Secret write; no implicit write retry or cleanup.
	if err := s.store.SaveLarkConfig(ctx, c); err != nil {
		return LarkView{}, err
	}
	if req.AppSecret != "" {
		if err := s.secrets.WriteLarkSecret(ctx, id, []byte(req.AppSecret)); err != nil {
			return LarkView{}, err
		}
	}
	return s.view(ctx, c)
}
func (s *LarkService) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.secrets == nil {
		return ErrLarkUnavailable
	}
	// The accepted selection can precede replacement of an old Pod/template.
	referenced, err := s.secrets.LarkSecretReferenced(ctx, id)
	if err != nil {
		return err
	}
	if referenced {
		return fmt.Errorf("Lark application is still projected by a worker: %w", apperr.ErrConflict)
	}
	// Foreign-key rejection must occur before any Secret deletion, including one remaining reference.
	if err := s.store.DeleteLarkConfig(ctx, id); err != nil {
		return err
	}
	return s.secrets.DeleteLarkSecret(ctx, id)
}
func (s *LarkService) Selected(ctx context.Context, id string) (LarkConfig, error) {
	selected, err := s.store.ContainerLarkConfig(ctx, id)
	if err != nil || selected == "" {
		return LarkConfig{}, err
	}
	return s.store.GetLarkConfig(ctx, selected)
}
func (s *LarkService) Resolve(ctx context.Context, id string) (LarkConfig, error) {
	c, err := s.store.GetLarkConfig(ctx, id)
	if err != nil {
		return c, err
	}
	if s.secrets == nil {
		return c, ErrLarkUnavailable
	}
	revision, err := s.secrets.LarkSecretRevision(ctx, id)
	if err != nil {
		return c, err
	}
	if revision == "" {
		return c, fmt.Errorf("Lark application Secret missing: %w", apperr.ErrConflict)
	}
	return c, nil
}

// Native accepts only feature-specific operations. Tokens and device codes never cross IPC.
// It binds the selected application into params before dispatch, including for audit.
func (s *LarkService) Native(ctx context.Context, worker, action string, params map[string]any) (json.RawMessage, error) {
	if s.runtime == nil {
		return nil, ErrLarkUnavailable
	}
	c, err := s.Selected(ctx, worker)
	if err != nil {
		return nil, err
	}
	revision := ""
	if c.ID != "" && s.secrets != nil {
		revision, err = s.secrets.LarkSecretRevision(ctx, c.ID)
		if err != nil {
			return nil, err
		}
	}
	params["configId"], params["appId"], params["secretRevision"] = c.ID, c.AppID, revision
	bounded, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	return s.runtime.Call(bounded, worker, "lark/"+action, params)
}
