// Package mcp owns shared connection sources and explicitly accepted worker inputs.
package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/support/secretpolicy"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
)

const Mask = "********"

var identifier = regexp.MustCompile(`^(mcp|public)-[0-9a-f]{24}$`)
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

type Binding struct {
	Env     map[string]string `json:"env,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}
type Request struct {
	Agents         []string           `json:"agents"`
	SourceIDs      []string           `json:"sourceIds"`
	UpsertSourceID string             `json:"upsertSourceId,omitempty"`
	Reload         bool               `json:"reload"`
	Confirmation   string             `json:"confirmation,omitempty"`
	Bindings       map[string]Binding `json:"bindings,omitempty"`
	// Public selection retains each target's accepted connections from the revision the adapter read.
	RetainSourceIDs map[string][]string `json:"-"`
	RetainRevision  *int64              `json:"-"`
}
type Operation struct {
	ID           string            `json:"id"`
	Status       string            `json:"status"`
	Agents       []string          `json:"agents"`
	Reload       bool              `json:"reload"`
	Delivery     map[string]string `json:"delivery"`
	Native       json.RawMessage   `json:"native,omitempty"`
	Connection   string            `json:"connection"`
	Registration string            `json:"registration"`
	Adoption     string            `json:"adoption"`
	Reason       string            `json:"reason,omitempty"`
}
type State struct {
	Revision  int64                  `json:"revision"`
	Digest    string                 `json:"digest"`
	Snapshot  mcpprojection.Snapshot `json:"snapshot"`
	Operation Operation              `json:"operation"`
}
type Preview struct {
	Request
	Revision        int64                  `json:"revision"`
	RuntimeRevision int64                  `json:"runtimeRevision"`
	Sources         []mcpprojection.Source `json:"sources"`
}
type Facts struct {
	Running               bool
	Revision              int64
	Agents                map[string]bool
	ExtendedPluginInstall bool
}
type Store interface {
	ListMCPSources(context.Context) ([]mcpprojection.Source, error)
	GetMCPSource(context.Context, string) (mcpprojection.Source, error)
	SaveMCPSource(context.Context, mcpprojection.Source) (mcpprojection.Source, error)
	DeleteMCPSource(context.Context, string, int64) error
	GetMCPState(context.Context, string) (State, error)
	AcceptMCP(context.Context, string, State, int64, ...string) error
	SetMCPOperation(context.Context, string, string, Operation) error
	RecoverMCPOperations(context.Context) error
}
type Secrets interface {
	ReadMCPSecret(context.Context, string, bool, string) ([]byte, error)
	WriteMCPSecret(context.Context, string, bool, []byte, []byte) error
	DeleteMCPSecret(context.Context, string, bool) error
}
type Runtime interface {
	Call(context.Context, string, string, any) (json.RawMessage, error)
}
type Environment interface {
	WaitLock(context.Context, string) (func(), error)
	MCPFacts(context.Context, string) (Facts, error)
	ProjectMCP(context.Context, string) error
}
type Service struct {
	store       Store
	secrets     Secrets
	runtime     Runtime
	environment Environment
	mu          sync.Mutex
}

func New(store Store, secrets Secrets, runtime Runtime, environment Environment) *Service {
	return &Service{store: store, secrets: secrets, runtime: runtime, environment: environment}
}
func (s *Service) Recover(ctx context.Context) error { return s.store.RecoverMCPOperations(ctx) }
func newID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("MCP identifier: %w", err)
	}
	return "mcp-" + hex.EncodeToString(b[:]), nil
}
func Digest(b []byte) string       { return fmt.Sprintf("%x", sha256.Sum256(b)) }
func validAgent(agent string) bool { return residentagents.Default().SupportsMCP(agent) }
func validate(v mcpprojection.Source) error {
	invalid := func() error { return fmt.Errorf("invalid MCP connection fields: %w", apperr.ErrInvalid) }
	if !identifier.MatchString(v.ID) || strings.TrimSpace(v.Name) == "" || len(v.Name) > 256 {
		return invalid()
	}
	if v.Transport == "stdio" {
		if v.Command == "" || v.URL != "" || len(v.Headers) != 0 {
			return invalid()
		}
	} else if v.Transport == "http" {
		u, err := url.Parse(v.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || v.Command != "" || len(v.Args) != 0 || len(v.Env) != 0 || v.CWD != "" {
			return invalid()
		}
	} else {
		return invalid()
	}
	for key, value := range v.Env {
		if !envName.MatchString(key) || strings.ContainsRune(value, 0) {
			return invalid()
		}
	}
	seenHeaders := map[string]bool{}
	for key, value := range v.Headers {
		name := strings.ToLower(key)
		if !headerName.MatchString(key) || strings.ContainsAny(value, "\x00\r\n") || seenHeaders[name] {
			return invalid()
		}
		seenHeaders[name] = true
	}
	b, err := json.Marshal(v)
	if err != nil || len(b) > mcpprojection.MaxBytes || strings.ContainsRune(v.Command+v.CWD+v.URL+strings.Join(v.Args, ""), 0) {
		return invalid()
	}
	ordinary, err := json.Marshal(struct {
		Name, Command, CWD, URL string
		Args                    []string
	}{v.Name, v.Command, v.CWD, v.URL, v.Args})
	if err != nil || secretpolicy.ValidateJSONContent(ordinary) != nil {
		return fmt.Errorf("credentials belong in MCP env or headers: %w", apperr.ErrInvalid)
	}
	return nil
}
func masked(v mcpprojection.Source) mcpprojection.Source {
	v.Env = maskMap(v.Env)
	v.Headers = maskMap(v.Headers)
	return v
}
func maskMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]string, len(values))
	for k := range values {
		out[k] = Mask
	}
	return out
}
func mergeValues(next, previous map[string]string) error {
	for k, value := range next {
		if value != Mask {
			continue
		}
		old, ok := previous[k]
		if !ok {
			return fmt.Errorf("MCP masked value has no saved value: %w", apperr.ErrInvalid)
		}
		next[k] = old
	}
	return nil
}
func (s *Service) List(ctx context.Context) ([]mcpprojection.Source, error) {
	return s.store.ListMCPSources(ctx)
}
func (s *Service) Get(ctx context.Context, id string) (mcpprojection.Source, error) {
	return s.store.GetMCPSource(ctx, id)
}
func (s *Service) Save(ctx context.Context, v mcpprojection.Source) (mcpprojection.Source, error) {
	if s.secrets == nil {
		return mcpprojection.Source{}, fmt.Errorf("MCP Secret storage unavailable: %w", apperr.ErrConflict)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	create := v.ID == ""
	if create {
		var err error
		v.ID, err = newID()
		if err != nil {
			return mcpprojection.Source{}, err
		}
		if v.Revision != 0 {
			return mcpprojection.Source{}, apperr.ErrInvalid
		}
	}
	var before []byte
	if !create {
		old, err := s.store.GetMCPSource(ctx, v.ID)
		if err != nil {
			return mcpprojection.Source{}, err
		}
		if old.Revision != v.Revision {
			return mcpprojection.Source{}, apperr.ErrConflict
		}
		before, err = s.secrets.ReadMCPSecret(ctx, v.ID, false, old.SecretDigest)
		if err != nil {
			return mcpprojection.Source{}, err
		}
		var exact mcpprojection.Source
		if json.Unmarshal(before, &exact) != nil || exact.ID != old.ID || exact.Revision != old.Revision {
			return mcpprojection.Source{}, fmt.Errorf("MCP source Secret differs from saved revision: %w", apperr.ErrConflict)
		}
		if err := mergeValues(v.Env, exact.Env); err != nil {
			return mcpprojection.Source{}, err
		}
		if err := mergeValues(v.Headers, exact.Headers); err != nil {
			return mcpprojection.Source{}, err
		}
	} else {
		if err := mergeValues(v.Env, nil); err != nil {
			return mcpprojection.Source{}, err
		}
		if err := mergeValues(v.Headers, nil); err != nil {
			return mcpprojection.Source{}, err
		}
	}
	if err := validate(v); err != nil {
		return mcpprojection.Source{}, err
	}
	v.Revision++
	encoded, err := json.Marshal(v)
	if err != nil {
		return mcpprojection.Source{}, fmt.Errorf("encode MCP source: %w", err)
	}
	if err := s.secrets.WriteMCPSecret(ctx, v.ID, false, encoded, before); err != nil {
		return mcpprojection.Source{}, errors.Join(err, s.restore(ctx, v.ID, false, before))
	}
	public := masked(v)
	public.SecretDigest = Digest(encoded)
	public.Revision--
	out, err := s.store.SaveMCPSource(ctx, public)
	if err != nil {
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		current, checkErr := s.store.GetMCPSource(checkCtx, v.ID)
		cancel()
		if checkErr == nil && current.Revision == v.Revision && current.SecretDigest == public.SecretDigest {
			return current, nil
		}
		if checkErr != nil && !errors.Is(checkErr, apperr.ErrNotFound) {
			return mcpprojection.Source{}, errors.Join(err, checkErr)
		}
		return mcpprojection.Source{}, errors.Join(err, s.restore(ctx, v.ID, false, before))
	}
	return out, nil
}
func (s *Service) restore(ctx context.Context, id string, worker bool, before []byte) error {
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	ctx = restoreCtx
	if len(before) == 0 {
		return s.secrets.DeleteMCPSecret(ctx, id, worker)
	}
	return s.secrets.WriteMCPSecret(ctx, id, worker, before, nil)
}
func (s *Service) Delete(ctx context.Context, id string, revision int64) error {
	if s.secrets == nil {
		return apperr.ErrConflict
	}
	if !identifier.MatchString(id) || revision < 1 {
		return apperr.ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.store.DeleteMCPSource(ctx, id, revision); err != nil {
		return err
	}
	return s.secrets.DeleteMCPSecret(ctx, id, false)
}
func (s *Service) State(ctx context.Context, id string) (State, error) {
	return s.store.GetMCPState(ctx, id)
}
func (s *Service) exact(ctx context.Context, id string) (mcpprojection.Source, error) {
	v, err := s.store.GetMCPSource(ctx, id)
	if err != nil {
		return mcpprojection.Source{}, err
	}
	if strings.HasPrefix(id, "public-") {
		return mcpprojection.Source{}, apperr.ErrInvalid
	}
	b, err := s.secrets.ReadMCPSecret(ctx, id, false, v.SecretDigest)
	if err != nil {
		return mcpprojection.Source{}, err
	}
	var exact mcpprojection.Source
	if json.Unmarshal(b, &exact) != nil || exact.ID != v.ID || exact.Revision != v.Revision {
		return mcpprojection.Source{}, fmt.Errorf("MCP source Secret differs from saved revision: %w", apperr.ErrConflict)
	}
	return exact, validate(exact)
}

// BindPublic only accepts the consumer's complete values; masks are never defaults.
func BindPublic(v mcpprojection.Source, binding Binding) (mcpprojection.Source, error) {
	bind := func(keys, values map[string]string) (map[string]string, error) {
		if len(keys) != len(values) {
			return nil, apperr.ErrInvalid
		}
		out := make(map[string]string, len(keys))
		for key := range keys {
			value, ok := values[key]
			if !ok || strings.TrimSpace(value) == "" || value == Mask {
				return nil, fmt.Errorf("personal MCP binding required: %w", apperr.ErrInvalid)
			}
			out[key] = value
		}
		return out, nil
	}
	var err error
	v.Env, err = bind(v.Env, binding.Env)
	if err != nil {
		return mcpprojection.Source{}, err
	}
	v.Headers, err = bind(v.Headers, binding.Headers)
	if err != nil {
		return mcpprojection.Source{}, err
	}
	return v, validate(v)
}
func (s *Service) selected(ctx context.Context, id string, binding Binding, accepted []mcpprojection.Source, retain bool) (mcpprojection.Source, error) {
	for _, source := range accepted {
		if source.ID == id {
			if retain || len(binding.Env) == 0 && len(binding.Headers) == 0 {
				return source, validate(source)
			}
			return BindPublic(source, binding)
		}
	}
	if retain {
		return mcpprojection.Source{}, apperr.ErrConfirmationExpired
	}
	v, err := s.store.GetMCPSource(ctx, id)
	if err != nil {
		return mcpprojection.Source{}, err
	}
	return BindPublic(v, binding)
}
func (s *Service) validateTarget(ctx context.Context, id string, req Request) (Facts, error) {
	if s.runtime == nil || s.secrets == nil {
		return Facts{}, apperr.ErrConflict
	}
	facts, err := s.environment.MCPFacts(ctx, id)
	if err != nil {
		return Facts{}, err
	}
	if !facts.Running {
		return Facts{}, fmt.Errorf("MCP application requires a running worker: %w", apperr.ErrConflict)
	}
	if len(req.Agents) == 0 || len(req.Agents) > 2 || req.SourceIDs == nil || len(req.SourceIDs) > 64 {
		return Facts{}, apperr.ErrInvalid
	}
	seen := map[string]bool{}
	for _, agent := range req.Agents {
		if !validAgent(agent) || !facts.Agents[agent] || seen[agent] || len(req.SourceIDs)+len(req.RetainSourceIDs[agent]) > 64 {
			return Facts{}, apperr.ErrInvalid
		}
		seen[agent] = true
	}
	if req.UpsertSourceID != "" && (len(req.SourceIDs) != 0 || len(req.Bindings) != 0 || len(req.RetainSourceIDs) != 0 || !strings.HasPrefix(req.UpsertSourceID, "mcp-")) {
		return Facts{}, apperr.ErrInvalid
	}
	seenSources := map[string]bool{}
	for _, sourceID := range req.SourceIDs {
		if seenSources[sourceID] {
			return Facts{}, apperr.ErrInvalid
		}
		seenSources[sourceID] = true
	}
	return facts, nil
}
func (s *Service) inspectRuntime(ctx context.Context, id string, agents []string) error {
	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := s.runtime.Call(inspectCtx, id, "mcp/inspect", map[string]any{"agents": agents})
	var inspection struct {
		Ready bool `json:"ready"`
		Busy  bool `json:"busy"`
	}
	if err != nil || json.Unmarshal(raw, &inspection) != nil || !inspection.Ready {
		return fmt.Errorf("MCP native layout unavailable; explicitly update runtime: %w", apperr.ErrConflict)
	}
	if inspection.Busy {
		return apperr.ErrOperationBusy
	}
	return nil
}
func (s *Service) buildPreview(ctx context.Context, id string, req Request, facts Facts) (Preview, error) {
	p := Preview{Request: req, Sources: []mcpprojection.Source{}}
	p.Confirmation = ""
	p.Bindings = nil
	state, err := s.store.GetMCPState(ctx, id)
	if err != nil {
		return p, err
	}
	if req.RetainRevision != nil && state.Revision != *req.RetainRevision {
		return p, apperr.ErrConfirmationExpired
	}
	if req.UpsertSourceID != "" {
		for _, agent := range req.Agents {
			entries := state.Snapshot.Agents[agent]
			if len(entries) >= 64 && !slices.ContainsFunc(entries, func(source mcpprojection.Source) bool { return source.ID == req.UpsertSourceID }) {
				return p, apperr.ErrInvalid
			}
		}
		source, err := s.store.GetMCPSource(ctx, req.UpsertSourceID)
		if err != nil {
			return p, err
		}
		p.Sources = append(p.Sources, source)
	}
	accepted := emptySnapshot()
	if state.Revision > 0 && (len(req.RetainSourceIDs) > 0 || slices.ContainsFunc(req.SourceIDs, func(id string) bool { return strings.HasPrefix(id, "public-") })) {
		data, err := s.secrets.ReadMCPSecret(ctx, id, true, state.Digest)
		if err != nil {
			return p, err
		}
		if Digest(data) != state.Digest || json.Unmarshal(data, &accepted) != nil {
			return p, apperr.ErrConflict
		}
	}
	for _, sourceID := range req.SourceIDs {
		var v mcpprojection.Source
		var err error
		if strings.HasPrefix(sourceID, "public-") {
			for _, agent := range req.Agents {
				v, err = s.selected(ctx, sourceID, req.Bindings[sourceID], accepted.Agents[agent], false)
				if err != nil {
					return p, err
				}
			}
			v = masked(v)
		} else {
			v, err = s.store.GetMCPSource(ctx, sourceID)
		}
		if err != nil {
			return p, err
		}
		p.Sources = append(p.Sources, v)
	}
	p.Revision, p.RuntimeRevision = state.Revision, facts.Revision
	b, err := json.Marshal(struct {
		ID              string
		Preview         Preview
		Bindings        map[string]Binding
		RetainSourceIDs map[string][]string
	}{id, p, req.Bindings, req.RetainSourceIDs})
	if err != nil {
		return p, fmt.Errorf("encode MCP preview: %w", err)
	}
	p.Confirmation = Digest(b)
	return p, nil
}
func (s *Service) Preview(ctx context.Context, id string, req Request) (Preview, error) {
	p := Preview{Request: req, Sources: []mcpprojection.Source{}}
	p.Confirmation = ""
	p.Bindings = nil
	facts, err := s.validateTarget(ctx, id, req)
	if err != nil {
		return p, err
	}
	p, err = s.buildPreview(ctx, id, req, facts)
	if err != nil {
		return p, err
	}
	if err := s.inspectRuntime(ctx, id, req.Agents); err != nil {
		p.Confirmation = ""
		return p, err
	}
	return p, nil
}
func emptySnapshot() mcpprojection.Snapshot {
	return mcpprojection.Snapshot{Agents: map[string][]mcpprojection.Source{}, Owned: map[string][]string{}}
}
func publicSnapshot(v mcpprojection.Snapshot) mcpprojection.Snapshot {
	out := emptySnapshot()
	for agent, entries := range v.Agents {
		out.Agents[agent] = make([]mcpprojection.Source, 0, len(entries))
		for _, entry := range entries {
			out.Agents[agent] = append(out.Agents[agent], masked(entry))
		}
	}
	for agent, names := range v.Owned {
		out.Owned[agent] = slices.Clone(names)
	}
	return out
}
func (s *Service) AcceptedDigest(ctx context.Context, id string) (string, error) {
	state, err := s.store.GetMCPState(ctx, id)
	if err != nil || state.Revision == 0 {
		return "", err
	}
	if s.secrets == nil {
		return "", apperr.ErrConflict
	}
	b, err := s.secrets.ReadMCPSecret(ctx, id, true, state.Digest)
	if err != nil {
		return "", err
	}
	if Digest(b) != state.Digest {
		return "", fmt.Errorf("accepted MCP Secret mismatch: %w", apperr.ErrConflict)
	}
	return state.Digest, nil
}
func (s *Service) Apply(ctx context.Context, id string, req Request) (Operation, error) {
	unlock, err := s.environment.WaitLock(ctx, id)
	if err != nil {
		return Operation{}, err
	}
	handoff := false
	defer func() {
		if !handoff {
			unlock()
		}
	}()
	if _, err := s.validateTarget(ctx, id, req); err != nil {
		return Operation{}, err
	}
	if err := s.inspectRuntime(ctx, id, req.Agents); err != nil {
		return Operation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	facts, err := s.validateTarget(ctx, id, req)
	if err != nil {
		return Operation{}, err
	}
	p, err := s.buildPreview(ctx, id, req, facts)
	if err != nil {
		return Operation{}, err
	}
	if p.Confirmation != req.Confirmation {
		return Operation{}, apperr.ErrConfirmationExpired
	}
	state, err := s.store.GetMCPState(ctx, id)
	if err != nil {
		return Operation{}, err
	}
	if state.Revision != p.Revision {
		return Operation{}, apperr.ErrConfirmationExpired
	}
	var before []byte
	snapshot := emptySnapshot()
	if state.Revision > 0 {
		before, err = s.secrets.ReadMCPSecret(ctx, id, true, state.Digest)
		if err != nil {
			return Operation{}, err
		}
		if Digest(before) != state.Digest || json.Unmarshal(before, &snapshot) != nil {
			return Operation{}, apperr.ErrConflict
		}
	}
	// Reuse only explicit private selections resolved for the first agent under s.mu.
	var firstSelections []mcpprojection.Source
	for agentIndex, agent := range req.Agents {
		if req.UpsertSourceID != "" {
			source := p.Sources[0]
			entries := snapshot.Agents[agent]
			if index := slices.IndexFunc(entries, func(entry mcpprojection.Source) bool { return entry.ID == source.ID }); index >= 0 {
				entries[index] = source
			} else {
				snapshot.Agents[agent] = append(entries, source)
			}
			if !slices.Contains(snapshot.Owned[agent], source.ID) {
				snapshot.Owned[agent] = append(snapshot.Owned[agent], source.ID)
			}
			continue
		}
		retained := req.RetainSourceIDs[agent]
		entries := make([]mcpprojection.Source, 0, len(retained)+len(req.SourceIDs))
		for _, sourceID := range retained {
			v, err := s.selected(ctx, sourceID, Binding{}, snapshot.Agents[agent], true)
			if err != nil {
				return Operation{}, err
			}
			entries = append(entries, v)
		}
		for i, sourceID := range req.SourceIDs {
			var v mcpprojection.Source
			var err error
			switch {
			case strings.HasPrefix(sourceID, "public-"):
				v, err = s.selected(ctx, sourceID, req.Bindings[sourceID], snapshot.Agents[agent], false)
			case agentIndex > 0:
				v = firstSelections[i]
			default:
				v, err = s.exact(ctx, sourceID)
			}
			if err != nil {
				return Operation{}, err
			}
			entries = append(entries, v)
		}
		if agentIndex == 0 {
			firstSelections = entries[len(retained):]
		}
		snapshot.Agents[agent] = entries
		for _, entry := range entries {
			if !slices.Contains(snapshot.Owned[agent], entry.ID) {
				snapshot.Owned[agent] = append(snapshot.Owned[agent], entry.ID)
			}
		}
	}
	b, err := json.Marshal(snapshot)
	if err != nil {
		return Operation{}, fmt.Errorf("encode accepted MCP: %w", err)
	}
	if len(b) > mcpprojection.MaxBytes {
		return Operation{}, apperr.ErrInvalid
	}
	opID, err := newID()
	if err != nil {
		return Operation{}, err
	}
	op := Operation{ID: opID, Status: "accepted", Agents: slices.Clone(req.Agents), Reload: req.Reload, Delivery: map[string]string{}, Connection: "unknown", Registration: "unknown", Adoption: "unknown"}
	next := State{Revision: state.Revision, Digest: Digest(b), Snapshot: publicSnapshot(snapshot), Operation: op}
	var selectedPublic []string
	for _, sourceID := range req.SourceIDs {
		if _, explicit := req.Bindings[sourceID]; explicit && strings.HasPrefix(sourceID, "public-") {
			selectedPublic = append(selectedPublic, sourceID)
		}
	}
	if err := s.secrets.WriteMCPSecret(ctx, id, true, b, before); err != nil {
		return op, errors.Join(err, s.restore(ctx, id, true, before))
	}
	if err := s.store.AcceptMCP(ctx, id, next, p.RuntimeRevision, selectedPublic...); err != nil {
		checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		current, checkErr := s.store.GetMCPState(checkCtx, id)
		cancel()
		if checkErr != nil {
			return op, errors.Join(err, checkErr)
		}
		if current.Operation.ID != op.ID || current.Digest != next.Digest {
			return op, errors.Join(err, s.restore(ctx, id, true, before))
		}
	}
	handoff = true
	go func() { defer unlock(); s.execute(id, next) }()
	return op, nil
}
func (s *Service) execute(id string, state State) {
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Second)
	defer cancel()
	op := state.Operation
	op.Status = "dispatched"
	if err := s.store.SetMCPOperation(ctx, id, op.ID, op); err != nil {
		slog.Error("MCP dispatch accounting failed", "worker", id)
		return
	}
	if err := s.environment.ProjectMCP(ctx, id); err != nil {
		op.Status = "unknown"
		op.Reason = "accepted-projection-unconfirmed"
	} else {
		raw, err := s.runtime.Call(ctx, id, "mcp/apply", map[string]any{"digest": state.Digest, "agents": op.Agents, "reload": op.Reload})
		var result struct {
			Delivery map[string]string `json:"delivery"`
			Native   json.RawMessage   `json:"native"`
			Reason   string            `json:"reason"`
		}
		op.Status, op.Reason = "unknown", "transport-or-result-unconfirmed"
		if err == nil && json.Unmarshal(raw, &result) == nil && len(result.Delivery) == len(op.Agents) {
			op.Delivery, op.Native, op.Reason = result.Delivery, result.Native, result.Reason
			op.Status = "completed"
			for _, agent := range op.Agents {
				if op.Delivery[agent] != "succeeded" {
					op.Status = "partial"
				}
			}
			if op.Reload {
				var native map[string]struct {
					Discovery struct {
						Status string `json:"status"`
					} `json:"discovery"`
					Sessions []struct {
						Status string `json:"status"`
						Reason string `json:"reason"`
					} `json:"sessions"`
				}
				if json.Unmarshal(op.Native, &native) != nil {
					op.Status = "unknown"
				} else {
					for _, agent := range op.Agents {
						evidence, ok := native[agent]
						if !ok || evidence.Discovery.Status != "succeeded" {
							op.Status = "partial"
							continue
						}
						for _, session := range evidence.Sessions {
							if session.Status != "succeeded" && !(session.Status == "skipped" && session.Reason == "next-start") {
								op.Status = "partial"
							}
						}
					}
				}
			}
		}
	}
	writeCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if err := s.store.SetMCPOperation(writeCtx, id, op.ID, op); err != nil {
		slog.Error("MCP result accounting failed", "worker", id)
	}
}

// ObserveInitial records startup delivery without replaying Reload after CP restart.
func (s *Service) ObserveInitial(ctx context.Context, id string) {
	if s.runtime == nil {
		return
	}
	state, err := s.store.GetMCPState(ctx, id)
	if err != nil || state.Revision == 0 || state.Operation.Status != "accepted" || state.Operation.Reload {
		return
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	raw, err := s.runtime.Call(inspectCtx, id, "mcp/inspect", map[string]any{"agents": state.Operation.Agents})
	cancel()
	var result struct {
		Digest   string            `json:"digest"`
		Delivery map[string]string `json:"delivery"`
	}
	op := state.Operation
	if err != nil || json.Unmarshal(raw, &result) != nil || result.Digest != state.Digest {
		op.Status, op.Reason = "unknown", "startup-delivery-unconfirmed"
	} else {
		op.Status, op.Delivery = "completed", result.Delivery
		for _, agent := range op.Agents {
			if op.Delivery[agent] != "succeeded" {
				op.Status = "partial"
			}
		}
	}
	if err := s.store.SetMCPOperation(ctx, id, op.ID, op); err != nil {
		slog.Error("MCP startup accounting failed", "worker", id)
	}
}
