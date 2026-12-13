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

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

const LarkVersion = "1.0.99"

var ErrLarkUnavailable = errors.New("Lark credential storage or worker runtime unavailable")
var ErrLarkLoginBusy = errors.New("Lark user login pending; complete or cancel authorization before changing the application")

type LarkConfig struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	AppID string `json:"appId"`
	Brand string `json:"brand"`
}
type LarkView struct {
	LarkConfig
	SecretSaved bool           `json:"secretSaved"`
	Workers     []string       `json:"workers"`
	Deliveries  []LarkDelivery `json:"deliveries,omitempty"`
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
	SetContainerLarkConfig(context.Context, string, string) error
}
type LarkSecrets interface {
	HasLarkSecret(context.Context, string) (bool, error)
	WriteLarkSecret(context.Context, string, []byte) error
	DeleteLarkSecret(context.Context, string) error
	ProjectLark(context.Context, string, LarkConfig) (LarkProjection, error)
	LarkRevision(context.Context, LarkConfig) (string, error)
}
type LarkRuntime interface {
	Call(context.Context, string, string, any) (json.RawMessage, error)
}
type LarkService struct {
	store       LarkStore
	secrets     LarkSecrets
	runtime     LarkRuntime
	environment LarkEnvironment
	mu          sync.Mutex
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
	saved := false
	if s.secrets != nil {
		saved, err = s.secrets.HasLarkSecret(ctx, c.ID)
	}
	return LarkView{LarkConfig: c, SecretSaved: saved, Workers: workers}, err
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
	result, err := s.save(ctx, id, req)
	s.mu.Unlock()
	if err != nil {
		return result, err
	}
	if req.AppSecret != "" {
		budget := larkRecheckBudget
		for _, worker := range result.Workers {
			result.Deliveries = append(result.Deliveries, s.redeliver(ctx, worker, result.ID, &budget))
		}
	}
	return result, nil
}

func (s *LarkService) save(ctx context.Context, id string, req LarkWrite) (LarkView, error) {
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
	if strings.TrimSpace(id) == "" {
		return LarkConfig{}, fmt.Errorf("Lark configuration is required: %w", apperr.ErrInvalid)
	}
	c, err := s.store.GetLarkConfig(ctx, id)
	if err != nil {
		return c, err
	}
	if s.secrets == nil {
		return c, ErrLarkUnavailable
	}
	saved, err := s.secrets.HasLarkSecret(ctx, id)
	if err != nil {
		return c, err
	}
	if !saved {
		return c, fmt.Errorf("Lark application Secret missing: %w", apperr.ErrConflict)
	}
	return c, nil
}

// Native accepts only feature-specific operations. Tokens and device codes never cross IPC.
// It binds the selected application into params before dispatch, including for audit.
func (s *LarkService) Native(ctx context.Context, worker, action string, params map[string]any) (json.RawMessage, error) {
	if s.environment == nil || (s.runtime == nil && action != "status") {
		return nil, ErrLarkUnavailable
	}
	unlock, err := s.environment.WaitLock(ctx, worker)
	if err != nil {
		return nil, err
	}
	defer unlock()
	facts, err := s.environment.LarkWorker(ctx, worker)
	if err != nil {
		return nil, err
	}
	if !facts.Running && action != "status" {
		return nil, fmt.Errorf("worker not running: %w", apperr.ErrConflict)
	}
	c, err := s.Selected(ctx, worker)
	if err != nil {
		return nil, err
	}
	params["configId"], params["appId"] = c.ID, c.AppID
	if s.secrets != nil && facts.Supported {
		revision, err := s.secrets.LarkRevision(ctx, c)
		if err != nil {
			if action != "status" {
				return nil, err
			}
		} else {
			params["revision"] = revision
		}
	}
	bounded, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	var out json.RawMessage
	err = ErrLarkUnavailable
	if facts.Running && s.runtime != nil {
		out, err = s.runtime.Call(bounded, worker, "lark/"+action, params)
	}
	if action != "status" {
		return out, err
	}
	// A disconnected runtime cannot erase the accepted selection or confirm delivery.
	state := map[string]any{"ready": false, "busy": false, "supported": facts.Supported,
		"user": map[string]string{"status": "unknown"}, "delivery": "unknown", "adoption": "unknown"}
	if err == nil {
		if decodeErr := json.Unmarshal(out, &state); decodeErr != nil {
			return nil, fmt.Errorf("decode Lark status: %w", decodeErr)
		}
	}
	if c.ID != "" {
		state["selection"] = c
	}
	return json.Marshal(state)
}
