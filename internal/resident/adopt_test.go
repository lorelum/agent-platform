package resident

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/k8s"
	"github.com/lorelum/agent-platform/internal/storage"
	"github.com/lorelum/agent-platform/internal/workerops"
)

// #91 adopt 存量纳管与拨号模板的测试（自 lifecycle_test.go 纯移动拆出，
// 共享 fakes 见 lifecycle_test.go；#92 live 后清理）。

// fakeAdoptSource 组合快照与 token 读回（原两个单能力 fake 的合并形态）。
type fakeAdoptSource struct {
	fakeInspector
	*fakeTokenEnsurer
}

func TestAdoptExistingRegistersRunning(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	op := &fakeOperator{}
	tok := &fakeTokenEnsurer{}
	spec := adoptSpec()

	if err := AdoptExisting(ctx, store, op, &fakeAdoptSource{fakeInspector{spec: spec}, tok}, "ctr-live", nil); err != nil {
		t.Fatalf("AdoptExisting: %v", err)
	}
	got, err := store.GetContainer(ctx, "ctr-live")
	if err != nil || got.Status != "running" || got.Name != "live-worker" {
		t.Fatalf("登记结果不符: %+v err=%v", got, err)
	}
	var refs storage.K8sRefs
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
}

func TestAdoptExistingIdempotentGuard(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	if err := createFixtureContainer(store, ctx, &storage.Container{ID: "ctr-live", Name: "live", Framework: "codex", Status: "running"}); err != nil {
		t.Fatal(err)
	}
	err := AdoptExisting(ctx, store, &fakeOperator{}, &fakeAdoptSource{fakeInspector{spec: adoptSpec()}, &fakeTokenEnsurer{}}, "ctr-live", nil)
	if err == nil || !strings.Contains(err.Error(), "已登记") {
		t.Fatalf("重复 adopt 应显式失败: %v", err)
	}
}

func TestAdoptExistingValidationFailureNoWrite(t *testing.T) {
	store := openLifecycleStore(t)
	ctx := context.Background()
	insp := &fakeAdoptSource{fakeInspector{err: errors.New("boom")}, &fakeTokenEnsurer{}}
	if err := AdoptExisting(ctx, store, &fakeOperator{}, insp, "ctr-live", nil); err == nil {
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
	if err := AdoptExisting(ctx, store, &fakeOperator{}, &fakeAdoptSource{fakeInspector{spec: adoptSpec()}, tok}, "ctr-live", nil); err == nil {
		t.Fatal("owned secret 读回失败应上抛（fail-closed）")
	}
	if _, err := store.GetContainer(ctx, "ctr-live"); err == nil {
		t.Fatal("secret 读回失败不得登记")
	}
}

func TestFormatDialAddr(t *testing.T) {
	if got := formatDialAddr("", "svc", "ns", 4600); got != "svc.ns.svc.cluster.local:4600" {
		t.Fatalf("默认模板不符: %s", got)
	}
	if got := formatDialAddr("{{service}}.{{namespace}}.cluster:{{port}}", "svc", "ns", 4600); got != "svc.ns.cluster:4600" {
		t.Fatalf("占位符模板不符: %s", got)
	}
	if got := formatDialAddr("10.0.0.1:4600", "svc", "ns", 4600); got != "10.0.0.1:4600" {
		t.Fatalf("字面地址应原样: %s", got)
	}
}

func TestManagerRegistrarDialTemplateOverride(t *testing.T) {
	logger := slog.Default()
	mgr := workerops.NewManager(logger, &errorTokenSource{})
	reg := NewManagerRegistrar(mgr, &errorTokenSource{}, "agents", "10.0.0.1:4600", logger)
	// 有界 ctx：字面地址不可达 → 拨号失败 → 退避重试到 ctx 超时
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := reg.Register(ctx, "ctr-x", k8s.ObjectRefs{Namespace: "agents", Service: "anything"}); err == nil {
		t.Fatal("字面模板下注册必然拨号失败（地址不可达），应显式返回错误")
	}
}
