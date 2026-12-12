package controlplane_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/assembly/connections"
	"github.com/lorelum/agent-platform/internal/assembly/instructions"
	"github.com/lorelum/agent-platform/internal/assembly/mcp"
	"github.com/lorelum/agent-platform/internal/assembly/skills"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
)

func TestCreationRejectsMissingAuthorizationAndNonActiveCatalog(t *testing.T) {
	upstreamFailure := errors.New("gateway unavailable")
	cases := []struct {
		name   string
		change func(*controlplane.CreateRequest, *controlplane.CreatorDeps)
		want   error
	}{
		{"missing GitHub", func(r *controlplane.CreateRequest, _ *controlplane.CreatorDeps) { r.GitHubConfigID = "" }, apperr.ErrInvalid},
		{"blank GitHub", func(r *controlplane.CreateRequest, _ *controlplane.CreatorDeps) { r.GitHubConfigID = " " }, apperr.ErrInvalid},
		{"blank Lark", func(r *controlplane.CreateRequest, _ *controlplane.CreatorDeps) { r.LarkConfigID = " " }, apperr.ErrInvalid},
		{"missing Codex profile", func(r *controlplane.CreateRequest, _ *controlplane.CreatorDeps) { r.CatalogProfileID = "" }, apperr.ErrInvalid},
		{"blank Codex profile", func(r *controlplane.CreateRequest, _ *controlplane.CreatorDeps) { r.CatalogProfileID = " " }, apperr.ErrInvalid},
		{"unknown profile", func(r *controlplane.CreateRequest, _ *controlplane.CreatorDeps) { r.CatalogProfileID = "missing" }, apperr.ErrNotFound},
		{"different Responses upstream", func(_ *controlplane.CreateRequest, d *controlplane.CreatorDeps) {
			d.ResponsesUpstream = func(context.Context) (string, error) { return "other", nil }
		}, apperr.ErrConflict},
		{"ambiguous Responses upstream", func(_ *controlplane.CreateRequest, d *controlplane.CreatorDeps) {
			d.ResponsesUpstream = func(context.Context) (string, error) { return "", nil }
		}, apperr.ErrConflict},
		{"upstream read failure", func(_ *controlplane.CreateRequest, d *controlplane.CreatorDeps) {
			d.ResponsesUpstream = func(context.Context) (string, error) { return "", upstreamFailure }
		}, upstreamFailure},
		{"unassociated profile", func(r *controlplane.CreateRequest, _ *controlplane.CreatorDeps) {
			r.CatalogProfileID = "prof-unassociated"
		}, apperr.ErrConflict},
		{"unknown GitHub", func(r *controlplane.CreateRequest, _ *controlplane.CreatorDeps) {
			r.GitHubConfigID = "github-000000000003"
		}, apperr.ErrNotFound},
		{"GitHub unavailable", func(_ *controlplane.CreateRequest, d *controlplane.CreatorDeps) { d.GitHub = nil }, connections.ErrUnavailable},
		{"GitHub authorization missing", func(r *controlplane.CreateRequest, _ *controlplane.CreatorDeps) {
			r.GitHubConfigID = "github-000000000002"
		}, apperr.ErrConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := openLifecycleStore(t)
			seedProfile(t, store, "prof-unassociated")
			if err := store.CreateGitHubConfig(context.Background(), connections.GitHubConfig{ID: "github-000000000002", Name: "unauthorized", AccountID: 456, Login: "other", SecretName: "github-000000000002-oauth"}); err != nil {
				t.Fatal(err)
			}
			request := controlplane.CreateRequest{Name: "rejected", Agents: []string{"codex"}, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID, IdempotencyKey: "rejected", RequestHash: "request"}
			creator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, func(d *controlplane.CreatorDeps) {
				tc.change(&request, d)
			})
			if _, _, err := creator.Submit(context.Background(), request); !errors.Is(err, tc.want) {
				t.Fatalf("admission: got %v, want %v", err, tc.want)
			}
			if _, err := store.GetContainerByIdempotencyKey(context.Background(), request.IdempotencyKey); !errors.Is(err, apperr.ErrNotFound) {
				t.Fatalf("rejected request was accepted: %v", err)
			}
		})
	}
}

type delayedReplayLookup struct{}

type replayLookupStore struct {
	controlplane.CreationStore
	missed chan struct{}
	resume <-chan struct{}
}

func (s *replayLookupStore) GetContainerByIdempotencyKey(ctx context.Context, key string) (environment.Container, error) {
	container, err := s.CreationStore.GetContainerByIdempotencyKey(ctx, key)
	if ctx.Value(delayedReplayLookup{}) == true && errors.Is(err, apperr.ErrNotFound) {
		close(s.missed)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return environment.Container{}, ctx.Err()
		}
	}
	return container, err
}

func TestConcurrentCreationReplaysBeforeRevalidatingUpstream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := openLifecycleStore(t)
	_, lifecycle, app := newLifecycleServicesWithConfig(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, nil, nil, nil)
	resumeLookup := make(chan struct{})
	delayed := &replayLookupStore{CreationStore: store, missed: make(chan struct{}), resume: resumeLookup}
	fixture := k8stest.NewGitHubFixture(t)
	if err := fixture.Secrets.WriteGitHubToken(ctx, fixtureGitHubConfigID, []byte("synthetic-creation-credential")); err != nil {
		t.Fatal(err)
	}
	if err := fixture.LarkSecrets.WriteLarkSecret(ctx, fixtureLarkConfigID, []byte("synthetic-lark-credential")); err != nil {
		t.Fatal(err)
	}
	upstreamStarted, resumeUpstream := make(chan struct{}), make(chan struct{})
	creator := controlplane.NewCreator(controlplane.CreatorDeps{
		Store:         delayed,
		Environment:   lifecycle,
		AgentConfig:   app,
		GitHub:        connections.New(store, fixture.Secrets, nil),
		Lark:          connections.NewLark(store, fixture.LarkSecrets, nil),
		MaxContainers: 10,
		ResponsesUpstream: func(ctx context.Context) (string, error) {
			if ctx.Value(delayedReplayLookup{}) == true {
				return "", errors.New("upstream unavailable after acceptance")
			}
			close(upstreamStarted)
			select {
			case <-resumeUpstream:
				return "fixture-responses", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	})
	request := controlplane.CreateRequest{Name: "concurrent", Agents: []string{"codex"}, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID, IdempotencyKey: "same-key", RequestHash: "same-request"}
	type result struct {
		container environment.Container
		replay    bool
		err       error
	}
	submit := func(ctx context.Context) <-chan result {
		done := make(chan result, 1)
		go func() {
			container, replay, err := creator.Submit(ctx, request)
			done <- result{container, replay, err}
		}()
		return done
	}
	first := submit(ctx)
	select {
	case <-upstreamStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	retry := submit(context.WithValue(ctx, delayedReplayLookup{}, true))
	select {
	case <-delayed.missed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(resumeUpstream)
	var accepted result
	select {
	case accepted = <-first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if accepted.err != nil || accepted.replay {
		t.Fatalf("first submission: %+v", accepted)
	}
	waitForStatus(t, store, accepted.container.ID, "running")
	close(resumeLookup)
	select {
	case replay := <-retry:
		if replay.err != nil || !replay.replay || replay.container.ID != accepted.container.ID {
			t.Fatalf("accepted request did not replay after upstream changed: %+v", replay)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestCreationRejectsCatalogUpstreamChangedDuringAdmission(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	creator, _ := newLifecycleServices(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil, func(d *controlplane.CreatorDeps) {
		d.ResponsesUpstream = func(ctx context.Context) (string, error) {
			profile, err := store.GetCatalogProfile(ctx, fixtureCatalogProfileID)
			if err != nil {
				return "", err
			}
			profile.UpstreamAlias = "other"
			if err := store.UpdateCatalogProfile(ctx, profile.ID, &profile); err != nil {
				return "", err
			}
			return "fixture-responses", nil
		}
	})
	request := controlplane.CreateRequest{Name: "changed-profile", Agents: []string{"codex"}, GitHubConfigID: fixtureGitHubConfigID, LarkConfigID: fixtureLarkConfigID, CatalogProfileID: fixtureCatalogProfileID, IdempotencyKey: "changed-profile", RequestHash: "request"}
	if _, _, err := creator.Submit(ctx, request); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("changed catalog upstream was accepted: %v", err)
	}
	if _, err := store.GetContainerByIdempotencyKey(ctx, request.IdempotencyKey); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("rejected request persisted a container: %v", err)
	}
}

type postReadyCallRuntime struct {
	mu      sync.Mutex
	methods map[string]int
	called  chan string
}

func (r *postReadyCallRuntime) Call(_ context.Context, _ string, method string, _ any) (json.RawMessage, error) {
	r.mu.Lock()
	if r.methods == nil {
		r.methods = make(map[string]int)
	}
	r.methods[method]++
	r.mu.Unlock()
	select {
	case r.called <- method:
	default:
	}
	switch method {
	case "skills/inspect", "instructions/inspect":
		return json.RawMessage(`{"busy":true}`), nil
	case "mcp/inspect":
		return json.RawMessage(`{"digest":"digest-initial","delivery":{"codex":"applied"}}`), nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func TestNewCreatorWiresProjectionAndPostReadyCallbacks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := openLifecycleStore(t)
	candidate := fixtureCombination()
	candidate.MCPVersion = "1"
	if err := store.SetResidentCandidate(ctx, candidate); err != nil {
		t.Fatal(err)
	}
	skillContent, err := json.Marshal([]skills.File{{Path: "SKILL.md", Mode: 0644, Data: []byte("# Initial")}})
	if err != nil {
		t.Fatal(err)
	}
	savedSkills, err := store.SaveSkills(ctx, []skills.Skill{{
		ID: "skill-initial", Name: "initial-skill", Directory: "initial-skill", Digest: skills.Hash(skillContent), Source: json.RawMessage(`{"kind":"upload"}`), Content: skillContent,
	}})
	if err != nil || len(savedSkills) != 1 {
		t.Fatalf("save skill: %v %+v", err, savedSkills)
	}
	tpl, err := store.SaveSkillTemplate(ctx, skills.SkillTemplate{ID: "tpl-initial", Name: "tpl-initial", Members: []string{savedSkills[0].ID}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := store.SaveInstruction(ctx, instructions.Instruction{ID: "inst-initial", Name: "inst-initial", Agent: "codex", Content: "Always verify."})
	if err != nil {
		t.Fatal(err)
	}

	var observedSpecs []environment.WorkerSpec
	var specMu sync.Mutex
	op := &fakeOperator{
		provisionObserver: func(spec environment.WorkerSpec) {
			specMu.Lock()
			observedSpecs = append(observedSpecs, spec)
			specMu.Unlock()
		},
	}
	runtime := &postReadyCallRuntime{called: make(chan string, 16)}
	cfg := lifecycleConfig()
	cfg.MaxContainers = 0 // Verify <= 0 defaults to 10.
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	env := environment.NewService(store, op, fakeWaiter{}, &fakeRegistrar{}, cfg, logger)
	facts := controlplane.ContentFacts{Environment: env}
	skillsApp := skills.NewApplication(store, runtime, facts, env, logger)
	instructionsApp := instructions.NewApplication(store, runtime, facts, env, logger)
	mcpSecrets := k8stest.NewMCPSecrets(t)
	mcpSvc := mcp.New(store, mcpSecrets, runtime, facts)
	fixture := k8stest.NewGitHubFixture(t)
	if err := fixture.Secrets.WriteGitHubToken(ctx, fixtureGitHubConfigID, []byte("synthetic-creation-credential")); err != nil {
		t.Fatal(err)
	}
	if err := fixture.LarkSecrets.WriteLarkSecret(ctx, fixtureLarkConfigID, []byte("synthetic-lark-credential")); err != nil {
		t.Fatal(err)
	}
	creator := controlplane.NewCreator(controlplane.CreatorDeps{
		Store:                store,
		Environment:          env,
		AgentConfig:          agentconfig.NewApplication(store, nil, env, nil, nil),
		GitHub:               connections.New(store, fixture.Secrets, nil),
		Lark:                 connections.NewLark(store, fixture.LarkSecrets, nil),
		Skills:               skillsApp,
		Instructions:         instructionsApp,
		MCP:                  mcpSvc,
		ResponsesUpstream:    func(context.Context) (string, error) { return "fixture-responses", nil },
		PaseoExposureEnabled: true,
		PaseoDomainSuffix:    "example.test",
		MaxContainers:        0,
	})

	skillPreview, err := skillsApp.InitialSkillsPreview(ctx, tpl.ID)
	if err != nil {
		t.Fatal(err)
	}
	instPreview, err := instructionsApp.InitialInstructionPreview(ctx, inst.ID)
	if err != nil {
		t.Fatal(err)
	}

	created, replay, err := creator.Submit(ctx, controlplane.CreateRequest{
		Name:              "postready-worker",
		Agents:            []string{"codex"},
		GitHubConfigID:    fixtureGitHubConfigID,
		LarkConfigID:      fixtureLarkConfigID,
		CatalogProfileID:  fixtureCatalogProfileID,
		SkillTemplateID:   tpl.ID,
		SkillConfirmation: skillPreview.Confirmation,
		Instructions:      []instructions.InstructionSelection{{ConfigID: inst.ID, Confirmation: instPreview.Confirmation}},
		IdempotencyKey:    "postready-worker",
		RequestHash:       "postready-worker",
	})
	if err != nil || replay {
		t.Fatalf("submit: %+v replay=%v err=%v", created, replay, err)
	}
	waitForStatus(t, store, created.ID, "running")

	// Verify projection provider ran with Paseo hostname derived by Creator.
	spec := op.lastProvisionSpec()
	if spec == nil || !strings.Contains(spec.Config.PaseoConfigJSON, created.ID+".example.test") {
		t.Fatalf("projection provider did not derive Paseo hostname: %+v", spec)
	}

	waitForMethod := func(want string) {
		t.Helper()
		for {
			runtime.mu.Lock()
			count := runtime.methods[want]
			runtime.mu.Unlock()
			if count > 0 {
				return
			}
			select {
			case <-runtime.called:
			case <-ctx.Done():
				t.Fatalf("PostReady callback did not invoke %s", want)
			}
		}
	}

	// Verify PostReady callback fired initial Skills and Instructions checks.
	waitForMethod("skills/inspect")
	waitForMethod("instructions/inspect")

	// Accept an initial MCP state with its Secret, release, wake, and reconcile
	// through environment.Service to verify both MCPDigest projection and PostReady MCP observation.
	mcpBytes := []byte(`{"mcpServers":{}}`)
	mcpDigest := mcp.Digest(mcpBytes)
	if err := mcpSecrets.WriteMCPSecret(ctx, created.ID, true, mcpBytes, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.AcceptMCP(ctx, created.ID, mcp.State{
		Revision: 0,
		Digest:   mcpDigest,
		Operation: mcp.Operation{
			ID:     "op-initial-mcp",
			Status: "accepted",
			Agents: []string{"codex"},
		},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := env.Release(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.RequestWake(ctx, created.ID); err != nil {
		t.Fatal(err)
	}
	if err := environment.NewReconciler(env, logger).ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, store, created.ID, "running")
	specMu.Lock()
	var sawMCPDigest bool
	for _, s := range observedSpecs {
		if s.Config.MCPDigest == mcpDigest {
			sawMCPDigest = true
		}
	}
	specMu.Unlock()
	if !sawMCPDigest {
		t.Fatalf("projection provider did not include accepted MCP digest")
	}
	waitForMethod("mcp/inspect")
}
