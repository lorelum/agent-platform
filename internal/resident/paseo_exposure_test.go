package resident

// paseo hostnames 派生测试（#127）：启用暴露面时 workerSpec 投影的
// paseo-config.json 注入 ctr-<hex12>.<域>（其余键保留）、采用名容器不派生、
// 形态意外 fail-closed。

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lorelum/agent-platform/internal/paseo"
	"github.com/lorelum/agent-platform/internal/storage"
)

func parseHostnames(t *testing.T, raw string) (hostnames []string, doc map[string]any) {
	t.Helper()
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("派生结果不是合法 JSON: %v\n%s", err, raw)
	}
	daemon, ok := doc["daemon"].(map[string]any)
	if !ok {
		t.Fatal("派生结果缺 daemon 对象")
	}
	list, _ := daemon["hostnames"].([]any)
	for _, h := range list {
		if s, ok := h.(string); ok {
			hostnames = append(hostnames, s)
		}
	}
	return hostnames, doc
}

// TestWorkerSpecDerivesPaseoHostnames 装配级：cfg 启用 → workerSpec 投影
// 含派生 hostname；未启用 → 与默认模板一致（hostnames=localhost，无派生）。
func TestWorkerSpecDerivesPaseoHostnames(t *testing.T) {
	store := openLifecycleStore(t)
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	creator.cfg.PaseoExposureEnabled = true
	creator.cfg.PaseoDomainSuffix = "agent.internal.lorelum.com"

	spec, err := creator.workerSpec(context.Background(), storage.Container{
		ID: "ctr-8ac18cbbc01a", Name: "m", Framework: "codex", Status: "running",
		K8sRefsJSON: fixtureTargetJSON(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	hostnames, _ := parseHostnames(t, spec.Config.PaseoConfigJSON)
	found := false
	for _, h := range hostnames {
		if h == "ctr-8ac18cbbc01a.agent.internal.lorelum.com" {
			found = true
		}
	}
	if !found {
		t.Fatalf("workerSpec 投影未含派生 hostname: %v", hostnames)
	}

	// 未启用：默认模板原样（localhost，无派生痕迹）
	creator.cfg.PaseoExposureEnabled = false
	spec2, err := creator.workerSpec(context.Background(), storage.Container{
		ID: "ctr-8ac18cbbc01a", Name: "m", Framework: "codex", Status: "running",
		K8sRefsJSON: fixtureTargetJSON(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if spec2.Config.PaseoConfigJSON != paseo.DefaultConfig() {
		t.Fatalf("未启用时投影应与默认模板一致（golden 零漂移口径），got %s", spec2.Config.PaseoConfigJSON)
	}
}

func TestWorkerSpecAdoptedNameKeepsPaseoConfig(t *testing.T) {
	store := openLifecycleStore(t)
	creator := NewCreator(store, &fakeOperator{}, fakeWaiter{}, &fakeRegistrar{}, lifecycleConfig(), nil)
	creator.cfg.PaseoExposureEnabled = true
	creator.cfg.PaseoDomainSuffix = "agent.internal.lorelum.com"
	spec, err := creator.workerSpec(context.Background(), storage.Container{
		ID: "codex-worker-1", Name: "legacy", Framework: "codex", Status: "running",
		K8sRefsJSON: fixtureTargetJSON(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if spec.Config.PaseoConfigJSON != paseo.DefaultConfig() {
		t.Fatal("adopted names must not derive a new Paseo hostname")
	}
}
