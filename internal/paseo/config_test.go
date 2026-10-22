package paseo

// paseo-config.json 原生配置测试：#127 hostnames 派生语义（替换而非追加、
// 其余键保留、形态意外 fail-closed）迁到配置所有者处。

import (
	"encoding/json"
	"reflect"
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

func TestWithHostnamesReplacesAndPreservesUnknownData(t *testing.T) {
	in := `{"version":1,"daemon":{"listen":"127.0.0.1:6767","hostnames":["localhost","stale.example"],"relay":{"enabled":false}},"future":{"nested":[1,2]},"agents":{"providers":{"copilot":{"enabled":false}}}}`
	out, err := WithHostnames(in, []string{"localhost", "ctr-8ac18cbbc01a.agent.internal.lorelum.com"})
	if err != nil {
		t.Fatal(err)
	}
	doc := parseConfig(t, out)
	want := parseConfig(t, in)
	want["daemon"].(map[string]any)["hostnames"] = []any{"localhost", "ctr-8ac18cbbc01a.agent.internal.lorelum.com"}
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("only daemon.hostnames may change:\ngot:  %#v\nwant: %#v", doc, want)
	}
}

func TestWithHostnamesFailClosed(t *testing.T) {
	for _, raw := range []string{`{not-json`, `{"version":1}`, `{"daemon":"unexpected"}`, `null`} {
		out, err := WithHostnames(raw, []string{"localhost"})
		if err == nil {
			t.Fatalf("形态意外应 fail-closed, input %s -> %s", raw, out)
		}
	}
}
