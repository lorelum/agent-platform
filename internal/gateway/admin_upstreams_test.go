package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 预置上游组激活（#146 / ADR 0010）：admin 面只收别名，凭据在 Store 内从
// 预置键拷入生效槽；未知别名 404、形状非法 400、未鉴权 401、重复激活幂等。

func presetFields() map[string]string {
	fields := testFields()
	fields[PresetBaseURLKey("corp")] = "http://upstream.example:3010"
	fields[PresetAPIKeyKey("corp")] = "test-preset-key-corp"
	return fields
}

func TestAdminActivateUpstreamAlias(t *testing.T) {
	fake := NewFakeSecretStore(presetFields())
	srv := newAdminServer(t, fake, nil)

	status, body := adminDo(t, srv, "POST", "/admin/upstreams/corp/activate", "", true)
	if status != 200 {
		t.Fatalf("首次激活状态码 = %d, 期望 200；body=%v", status, body)
	}
	if got := body["upstreamBaseURL"]; got != "http://upstream.example:3010" {
		t.Fatalf("生效 baseURL = %v, 期望预置组取值", got)
	}
	apiKey, _ := body["apiKey"].(map[string]any)
	if apiKey == nil || apiKey["configured"] != true {
		t.Fatalf("apiKey 视图 = %v, 期望 configured=true", body["apiKey"])
	}
	if fp, _ := apiKey["fingerprint"].(string); fp == "" || fp == "test-preset-key-corp" {
		t.Fatalf("fingerprint = %q：必须是脱敏指纹且不得等于明文", fp)
	}
	// key 明文不得出现在响应里（密钥红线）
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("序列化响应: %v", err)
	}
	if strings.Contains(string(raw), "test-preset-key-corp") {
		t.Fatalf("响应体泄漏 key 明文: %s", raw)
	}

	// 生效槽已写入预置组取值（Secret 内拷贝，而非控制面传值）
	fake.mu.Lock()
	activeBase := string(fake.fields[SecretKeyUpstreamBaseURL])
	activeKey := string(fake.fields[SecretKeyUpstreamAPIKey])
	fake.mu.Unlock()
	if activeBase != "http://upstream.example:3010" || activeKey != "test-preset-key-corp" {
		t.Fatalf("生效槽 = (%q, %q), 期望预置组取值", activeBase, activeKey)
	}

	// 幂等：再次激活同组 → 200（无变更，generation 不递增）
	status2, body2 := adminDo(t, srv, "POST", "/admin/upstreams/corp/activate", "", true)
	if status2 != 200 {
		t.Fatalf("重复激活状态码 = %d, 期望 200（幂等）；body=%v", status2, body2)
	}
	if body2["generation"] != body["generation"] {
		t.Fatalf("重复激活 generation 变了: %v → %v", body["generation"], body2["generation"])
	}
}

func TestAdminActivateUpstreamAliasErrors(t *testing.T) {
	fake := NewFakeSecretStore(presetFields())
	srv := newAdminServer(t, fake, nil)

	cases := []struct {
		name   string
		path   string
		auth   bool
		status int
	}{
		{"未鉴权", "/admin/upstreams/corp/activate", false, 401},
		{"未知别名", "/admin/upstreams/nope/activate", true, 404},
		{"大写非法", "/admin/upstreams/CORP/activate", true, 400},
		{"中划线开头非法", "/admin/upstreams/-corp/activate", true, 400},
		{"路径穿越形状非法", "/admin/upstreams/a%2F..%2Fb/activate", true, 400},
		{"空别名非法", "/admin/upstreams//activate", true, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := adminDo(t, srv, "POST", tc.path, "", tc.auth)
			if status != tc.status {
				t.Fatalf("状态码 = %d, 期望 %d；body=%v", status, tc.status, body)
			}
		})
	}

	// 错误方法（GET）不在白名单 → 404，与既有分发语义一致
	if status, _ := adminDo(t, srv, "GET", "/admin/upstreams/corp/activate", "", true); status != 404 {
		t.Fatalf("GET 该路径状态码 = %d, 期望 404", status)
	}
}

// 预置组存在但取值为空 = 未定义（集群侧配置问题）→ 404，不落到 Apply。
func TestAdminActivateUpstreamAliasEmptyPreset(t *testing.T) {
	fields := presetFields()
	fields[PresetAPIKeyKey("corp")] = ""
	fake := NewFakeSecretStore(fields)
	srv := newAdminServer(t, fake, nil)
	if status, body := adminDo(t, srv, "POST", "/admin/upstreams/corp/activate", "", true); status != 404 {
		t.Fatalf("空取值预置组状态码 = %d, 期望 404；body=%v", status, body)
	}
}

// 预置组 origin 非法（生产矩阵外的端口）→ 400，且生效槽保持原值不动。
// 这里必须用生产矩阵：startTestStore 注入 Permissive（httptest 随机端口需要），
// 端口矩阵的语义在生产矩阵下才能体现（ADR 0004）。
func TestAdminActivateUpstreamAliasInvalidPresetOrigin(t *testing.T) {
	fields := testFields()
	fields[PresetBaseURLKey("bad")] = "http://upstream.example:9999" // 矩阵外端口
	fields[PresetAPIKeyKey("bad")] = "test-preset-key-bad"
	fake := NewFakeSecretStore(fields)
	store, err := StartStore(context.Background(), fake, StoreOptions{
		BackoffBase:  time.Millisecond,
		BackoffMax:   5 * time.Millisecond,
		PatchTimeout: 2 * time.Second,
		// Matrix 零值 = 生产矩阵
	})
	if err != nil {
		t.Fatalf("StartStore: %v", err)
	}
	t.Cleanup(store.Close)
	eventually(t, "watch 建立", func() bool { return fake.WatcherCount() > 0 })
	srv := httptest.NewServer(NewAdminPlane(store, AdminOptions{Exec: NewExecAuth(ExecAuthOptions{})}).Handler())
	t.Cleanup(srv.Close)

	if status, body := adminDo(t, srv, "POST", "/admin/upstreams/bad/activate", "", true); status != 400 {
		t.Fatalf("非法预置组状态码 = %d, 期望 400；body=%v", status, body)
	}
	fake.mu.Lock()
	activeBase := string(fake.fields[SecretKeyUpstreamBaseURL])
	fake.mu.Unlock()
	if activeBase != "http://upstream.example:3000" {
		t.Fatalf("生效槽被改动: %q（非法预置组不得生效）", activeBase)
	}
}

// 手工 PUT 与 alias 激活并列：手工切换后 active 无匹配组（由控制面按取值判定，
// 此处只验证网关侧两种写路径互不干扰）。
func TestManualPutThenAliasActivate(t *testing.T) {
	fake := NewFakeSecretStore(presetFields())
	srv := newAdminServer(t, fake, nil)

	if status, _ := adminDo(t, srv, "PUT", "/admin/config", `{"upstreamBaseURL":"http://upstream.example:3001"}`, true); status != 200 {
		t.Fatalf("手工 PUT 状态码 = %d, 期望 200", status)
	}
	status, body := adminDo(t, srv, "POST", "/admin/upstreams/corp/activate", "", true)
	if status != 200 {
		t.Fatalf("手工切换后激活预置组状态码 = %d, 期望 200；body=%v", status, body)
	}
	if got := body["upstreamBaseURL"]; got != "http://upstream.example:3010" {
		t.Fatalf("生效 baseURL = %v, 期望预置组取值", got)
	}
}

func TestValidUpstreamAlias(t *testing.T) {
	cases := map[string]bool{
		"corp":                  true,
		"a":                     true,
		"a1-b2":                 true,
		"":                      false,
		"-corp":                 false,
		"corp-":                 false,
		"CORP":                  false,
		"corp_a":                false,
		"a b":                   false,
		"a/b":                   false,
		"a\\b":                  false,
		"..":                    false,
		"a..b":                  false,
		"a.b":                   false,
		"上游":                    false,
		"corp-base":             true,
		"upstream-":             false,
		"0123456789":            true,
		strings.Repeat("a", 63): true,
		strings.Repeat("a", 64): false, // 超长
	}
	for alias, want := range cases {
		if got := ValidUpstreamAlias(alias); got != want {
			t.Errorf("ValidUpstreamAlias(%q) = %v, 期望 %v", alias, got, want)
		}
	}
}

// ActivateUpstreamAlias 对 Secret 读取失败做显式 signalling（不静默降级）。
func TestActivateUpstreamAliasSecretReadFailure(t *testing.T) {
	fake := NewFakeSecretStore(presetFields())
	store := startTestStore(t, fake)
	fake.FailNextGet(errors.New("apiserver 不可达"))
	if _, err := store.ActivateUpstreamAliasConfirmed(context.Background(), ProtocolResponses, "corp"); err == nil {
		t.Fatal("Secret 读取失败应返回错误")
	}
}
