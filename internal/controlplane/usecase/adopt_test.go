package usecase_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	storage "github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/codex"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
)

// #91 adopt 存量纳管与拨号模板的测试（自 lifecycle_test.go 纯移动拆出，
// 共享 fakes 见 lifecycle_test.go；#92 live 后清理）。

// fakeAdoptSource 组合快照与 token 读回（原两个单能力 fake 的合并形态）。
type fakeAdoptSource struct {
	fakeInspector
	*fakeTokenEnsurer
}

func TestAdoptExistingRegistersRunning(t *testing.T) {
	ctx := context.Background()
	store, err := storage.Open(ctx, filepath.Join(t.TempDir(), "adopt.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	identity, err := accounts.NewWithMinCostForTest(store)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := identity.Initialize(ctx, "operator", rand.Text())
	if err != nil {
		t.Fatal(err)
	}
	op := &fakeOperator{}
	tok := &fakeTokenEnsurer{}
	spec := adoptSpec()
	original, err := agentconfig.AcceptCatalogData(`{"entries":[{"displayName":"Retained","model":"retained-model","contextWindow":123,"reasoningLevels":["low"]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	var catalog codex.Config
	if err := json.Unmarshal([]byte(original), &catalog); err != nil {
		t.Fatal(err)
	}
	spec.Config.ConfigTOML, spec.Config.ModelCatalogJSON = catalog.ConfigTOML, catalog.ModelCatalogJSON

	if err := environment.AdoptExisting(ctx, store, op, &fakeAdoptSource{fakeInspector{spec: spec}, tok}, "ctr-live", nil); err != nil {
		t.Fatalf("AdoptExisting: %v", err)
	}
	got, err := store.GetContainer(ctx, "ctr-live")
	if err != nil || got.Status != "running" || got.Name != "live-worker" {
		t.Fatalf("登记结果不符: %+v err=%v", got, err)
	}
	var refs environment.K8sRefs
	if err := json.Unmarshal([]byte(got.K8sRefsJSON), &refs); err != nil {
		t.Fatal(err)
	}
	if !refs.Complete || refs.Source != "adopted" || refs.Deployment != "ctr-live" || len(refs.SecretRefs) != 1 || refs.SecretRefs[0] != "ctr-live-ipc" {
		t.Fatalf("refs 不符: %+v", refs)
	}
	if got.ConfigJSON != `{"revision":7}` || !strings.Contains(got.ResourcesJSON, `"500m"`) {
		t.Fatalf("期望态反推不符: config=%q resources=%s", got.ConfigJSON, got.ResourcesJSON)
	}
	// 纯登记：不 Provision、Secret 读回一次（不写引用型 Secret）
	if provision, _, _ := op.calls(); provision != 0 {
		t.Fatalf("adopt 不应触发 Provision: %d", provision)
	}
	if tok.calls != 1 {
		t.Fatalf("owned secret 读回应恰一次: %d", tok.calls)
	}
	if got.OwnerUserID != "" || got.CatalogSnapshotJSON != "" {
		t.Fatal("adopt inferred ownership or accepted catalog")
	}
	scoped := accounts.WithAccess(ctx, accounts.Access{ActorID: owner.ID, OwnerID: owner.ID})
	if _, err := store.ResourceOwner(scoped, "containers", got.ID); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("pending registration should require explicit mapping: %v", err)
	}
	creator := usecase.NewCreator(usecase.CreatorDeps{
		Store:         store,
		Environment:   environment.NewService(store, op, nil, nil, "agents", nil),
		MaxContainers: 10,
	})
	if _, _, _, err := creator.PrepareProjection(ctx, got, codexProjectionAgents()); err == nil {
		t.Fatal("pending registration recovered without accepted catalog")
	}
	data, err := json.Marshal(map[string]any{
		"owners": map[string]map[string]string{"containers": {got.ID: owner.ID}},
		"catalogs": map[string]any{got.ID: map[string]string{
			"profileId": "", "configTOML": spec.Config.ConfigTOML, "modelCatalogJSON": spec.Config.ModelCatalogJSON,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var mapping storage.OwnershipMapping
	if err := json.Unmarshal(data, &mapping); err != nil {
		t.Fatal(err)
	}
	if err := store.MigrateOwnership(ctx, mapping); err != nil {
		t.Fatal(err)
	}
	recovered, err := store.GetContainer(scoped, got.ID)
	if err != nil || recovered.OwnerUserID != owner.ID {
		t.Fatalf("owner cannot read explicitly mapped registration: %v", err)
	}
	projection, _, _, err := creator.PrepareProjection(scoped, recovered, codexProjectionAgents())
	if err != nil || projection.ConfigTOML != spec.Config.ConfigTOML || projection.ModelCatalogJSON != spec.Config.ModelCatalogJSON {
		t.Fatalf("recovery did not preserve original ConfigMap catalog bytes: %v", err)
	}
}

func TestAdoptExistingIdempotentGuard(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: "ctr-live", Name: "live", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	tok := &fakeTokenEnsurer{}
	err := environment.AdoptExisting(ctx, store, &fakeOperator{}, &fakeAdoptSource{fakeInspector{spec: adoptSpec()}, tok}, "ctr-live", nil)
	if err == nil {
		t.Fatal("重复 adopt 应显式失败")
	}
	got, err := store.GetContainer(ctx, "ctr-live")
	if err != nil || got.Name != "live" || got.Status != "running" || got.K8sRefsJSON != "" {
		t.Fatalf("重复 adopt 不得覆盖原登记: %+v err=%v", got, err)
	}
	if tok.calls != 0 {
		t.Fatal("重复 adopt 不得读取 IPC Secret")
	}
}

func TestAdoptExistingValidationFailureNoWrite(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	insp := &fakeAdoptSource{fakeInspector{err: errors.New("boom")}, &fakeTokenEnsurer{}}
	if err := environment.AdoptExisting(ctx, store, &fakeOperator{}, insp, "ctr-live", nil); err == nil {
		t.Fatal("快照读取失败应上抛")
	}
	if _, err := store.GetContainer(ctx, "ctr-live"); err == nil {
		t.Fatal("校验失败不得写 DB")
	}
}

func TestAdoptExistingSecretReadbackFails(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	tok := &fakeTokenEnsurer{err: errors.New("归属不符")}
	if err := environment.AdoptExisting(ctx, store, &fakeOperator{}, &fakeAdoptSource{fakeInspector{spec: adoptSpec()}, tok}, "ctr-live", nil); err == nil {
		t.Fatal("owned secret 读回失败应上抛（fail-closed）")
	}
	if _, err := store.GetContainer(ctx, "ctr-live"); err == nil {
		t.Fatal("secret 读回失败不得登记")
	}
}

func TestAdoptOnePieceRefusesBeforeRegistrationOrCredentialRead(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	spec := adoptSpec()
	spec.AgentImages = nil
	token := &fakeTokenEnsurer{}
	source := &fakeAdoptSource{fakeInspector{spec: spec}, token}
	if err := environment.AdoptExisting(ctx, store, &fakeOperator{}, source, "ctr-live", nil); !errors.Is(err, environment.ErrIncomplete) {
		t.Fatalf("one-piece adoption accepted: %v", err)
	}
	if _, err := store.GetContainer(ctx, "ctr-live"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("unsupported worker registered: %v", err)
	}
	if token.calls != 0 {
		t.Fatal("unsupported adoption read authentication material")
	}
}
