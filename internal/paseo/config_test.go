package paseo

// paseo-config.json 原生配置测试：#127 hostnames 派生语义（替换而非追加、
// 其余键保留、形态意外 fail-closed）迁到配置所有者处。

import (
	"encoding/json"
	"strings"
	"testing"
)

func parseConfig(t *testing.T, raw string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("结果不是合法 JSON: %v\n%s", err, raw)
	}
	return doc
}

func daemonHostnames(t *testing.T, doc map[string]any) []string {
	t.Helper()
	daemon, ok := doc["daemon"].(map[string]any)
	if !ok {
		t.Fatal("结果缺 daemon 对象")
	}
	list, _ := daemon["hostnames"].([]any)
	hostnames := make([]string, 0, len(list))
	for _, h := range list {
		s, ok := h.(string)
		if !ok {
			t.Fatalf("hostname 非字符串: %v", h)
		}
		hostnames = append(hostnames, s)
	}
	return hostnames
}

func TestWithHostnamesFromDefaultConfig(t *testing.T) {
	out, err := WithHostnames(DefaultConfig(), []string{"localhost", "ctr-8ac18cbbc01a.agent.internal.lorelum.com"})
	if err != nil {
		t.Fatal(err)
	}
	doc := parseConfig(t, out)
	hostnames := daemonHostnames(t, doc)
	if len(hostnames) != 2 || hostnames[0] != "localhost" || hostnames[1] != "ctr-8ac18cbbc01a.agent.internal.lorelum.com" {
		t.Fatalf("hostnames 替换不符: %v", hostnames)
	}
	// 其他键保留（map 往返不丢 cors/relay/listen/app/providers）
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
	agents, ok := doc["agents"].(map[string]any)
	if !ok {
		t.Fatal("顶层 agents 键丢失")
	}
	if _, ok := agents["providers"]; !ok {
		t.Fatal("agents.providers 键丢失")
	}
}

func TestWithHostnamesReplacesAndPreservesUnknownData(t *testing.T) {
	in := `{"version":1,"daemon":{"listen":"127.0.0.1:6767","hostnames":["localhost","stale.example"],"relay":{"enabled":false}},"future":{"nested":[1,2]},"agents":{"providers":{"copilot":{"enabled":false}}}}`
	out, err := WithHostnames(in, []string{"localhost", "ctr-8ac18cbbc01a.agent.internal.lorelum.com"})
	if err != nil {
		t.Fatal(err)
	}
	doc := parseConfig(t, out)
	hostnames := daemonHostnames(t, doc)
	if len(hostnames) != 2 || hostnames[1] != "ctr-8ac18cbbc01a.agent.internal.lorelum.com" {
		t.Fatalf("默认模板历史值不应残留: %v", hostnames)
	}
	if _, ok := doc["future"]; !ok {
		t.Fatal("未知顶层键丢失")
	}
	daemon := doc["daemon"].(map[string]any)
	if daemon["listen"] != "127.0.0.1:6767" {
		t.Fatalf("daemon.listen 被改写: %v", daemon["listen"])
	}
	if _, ok := daemon["relay"]; !ok {
		t.Fatal("daemon.relay 键丢失")
	}
}

func TestWithHostnamesFailClosed(t *testing.T) {
	for _, raw := range []string{`{not-json`, `{"version":1}`, `{"daemon":"unexpected"}`, `null`} {
		out, err := WithHostnames(raw, []string{"localhost"})
		if err == nil {
			t.Fatalf("形态意外应 fail-closed, input %s -> %s", raw, out)
		}
	}
	if _, err := WithHostnames(`{"version":1}`, []string{"localhost"}); err == nil || !strings.Contains(err.Error(), "daemon") {
		t.Fatalf("缺 daemon 对象应报错并指向 daemon, got %v", err)
	}
}
