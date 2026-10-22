package resident

// paseo hostnames 派生测试（#127）：启用暴露面时 workerSpec 投影的
// paseo-config.json 注入 ctr-<hex12>.<域>（其余键保留）、采用名容器不派生、
// 形态意外 fail-closed。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/agents/codex"
	"github.com/lorelum/agent-platform/internal/k8s"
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

func TestDerivePaseoHostnames(t *testing.T) {
	proj := k8s.ConfigProjection(codex.DefaultConfig())
	err := derivePaseoHostnames(&proj, "ctr-8ac18cbbc01a", "agent.internal.lorelum.com")
	if err != nil {
		t.Fatal(err)
	}
	hostnames, doc := parseHostnames(t, proj.PaseoConfigJSON)
	if len(hostnames) != 2 || hostnames[0] != "localhost" || hostnames[1] != "ctr-8ac18cbbc01a.agent.internal.lorelum.com" {
		t.Fatalf("hostnames 派生不符: %v", hostnames)
	}
	// 其他键保留（map 往返不丢 cors/relay/app）
	daemon := doc["daemon"].(map[string]any)
	if _, ok := daemon["cors"]; !ok {
		t.Fatal("daemon.cors 键丢失")
	}
	if _, ok := daemon["listen"]; !ok {
		t.Fatal("daemon.listen 键丢失")
	}
	if _, ok := doc["app"]; !ok {
		t.Fatal("顶层 app 键丢失")
	}
}

func TestDerivePaseoHostnamesAdoptedNameNoop(t *testing.T) {
	proj := k8s.ConfigProjection(codex.DefaultConfig())
	before := proj.PaseoConfigJSON
	// 采用名形态（baseline 遗留）不派生——原样透传
	if err := derivePaseoHostnames(&proj, "codex-worker-1", "agent.internal.lorelum.com"); err != nil {
		t.Fatal(err)
	}
	if proj.PaseoConfigJSON != before {
		t.Fatal("采用名容器不应被派生改写")
	}
}

func TestDerivePaseoHostnamesFailClosed(t *testing.T) {
	proj := k8s.ConfigProjection{PaseoConfigJSON: `{not-json`}
	if err := derivePaseoHostnames(&proj, "ctr-8ac18cbbc01a", "agent.internal.lorelum.com"); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
	proj = k8s.ConfigProjection{PaseoConfigJSON: `{"version":1}`}
	if err := derivePaseoHostnames(&proj, "ctr-8ac18cbbc01a", "agent.internal.lorelum.com"); err == nil || !strings.Contains(err.Error(), "daemon") {
		t.Fatalf("缺 daemon 对象应 fail-closed 报错, got %v", err)
	}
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
	if spec2.Config.PaseoConfigJSON != codex.DefaultConfig().PaseoConfigJSON {
		t.Fatalf("未启用时投影应与默认模板一致（golden 零漂移口径），got %s", spec2.Config.PaseoConfigJSON)
	}
}
