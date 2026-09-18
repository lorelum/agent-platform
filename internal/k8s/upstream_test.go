package k8s

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func seedGatewaySecret(t *testing.T, c *Client, baseURL, apiKey string) {
	t.Helper()
	seedGatewaySecretFields(t, c, map[string]string{GatewayKeyUpstreamBase: baseURL, GatewayKeyUpstreamKey: apiKey})
}

// seedGatewaySecretFields 以显式字段集写 Secret（预置组用例需要额外键）。
func seedGatewaySecretFields(t *testing.T, c *Client, fields map[string]string) {
	t.Helper()
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: GatewaySecretName, Namespace: "agents"}, Data: map[string][]byte{}}
	for k, v := range fields {
		if v != "" {
			sec.Data[k] = []byte(v)
		}
	}
	secrets := c.clientset.CoreV1().Secrets("agents")
	if _, err := secrets.Create(context.Background(), sec, metav1.CreateOptions{}); err == nil {
		return
	}
	if _, err := secrets.Update(context.Background(), sec, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// TestFetchUpstreamModelsHappyPath 读网关 Secret 凭据 → GET /v1/models →
// 名单投影；凭据以 Bearer 头发送。
func TestFetchUpstreamModelsHappyPath(t *testing.T) {
	c, _ := newFakeOperator(t)
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/models" {
			t.Errorf("path=%s, want /v1/models", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-5.6-luna"},{"id":"glm-5"},{"id":""},{"owned_by":"x"}]}`))
	}))
	defer upstream.Close()
	seedGatewaySecret(t, c, upstream.URL, "sk-test-fixture")

	models, err := c.FetchUpstreamModels(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer sk-test-fixture" {
		t.Fatalf("Authorization=%q", gotAuth)
	}
	if len(models) != 2 || models[0].ID != "gpt-5.6-luna" || models[1].ID != "glm-5" {
		t.Fatalf("名单投影错: %+v", models)
	}
}

// TestFetchUpstreamModelsWithAlias 预置组取数（#146）：读 upstream-<alias>-* 键，
// 未配置 → ErrUpstreamAliasNotFound（区分于生效槽未配置 503 语义）。
func TestFetchUpstreamModelsWithAlias(t *testing.T) {
	c, _ := newFakeOperator(t)
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-v4"}]}`))
	}))
	defer upstream.Close()

	seedGatewaySecretFields(t, c, map[string]string{
		GatewayKeyUpstreamBase:   "https://active.example",
		GatewayKeyUpstreamKey:    "sk-test-active",
		PresetBaseURLKey("corp"): upstream.URL,
		PresetAPIKeyKey("corp"):  "sk-test-preset-corp",
	})
	models, err := c.FetchUpstreamModels(context.Background(), "corp")
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer sk-test-preset-corp" {
		t.Fatalf("应使用预置组凭据, Authorization=%q", gotAuth)
	}
	if len(models) != 1 || models[0].ID != "deepseek-v4" {
		t.Fatalf("名单投影错: %+v", models)
	}

	if _, err := c.FetchUpstreamModels(context.Background(), "nope"); !errors.Is(err, ErrUpstreamAliasNotFound) {
		t.Fatalf("未知别名期望 ErrUpstreamAliasNotFound, got %v", err)
	}
	if _, err := c.FetchUpstreamModels(context.Background(), "Corp"); !errors.Is(err, ErrUpstreamAliasNotFound) {
		t.Fatalf("非法形状别名期望 ErrUpstreamAliasNotFound, got %v", err)
	}
}

// TestListUpstreamGroups 列表（别名 + baseURL + key 指纹）与生效组判定
// （#146 / #156 / ADR 0010）：active 由取值一致判定；半配置组不出现在列表；
// 手工切换（生效槽无匹配组）→ active 空。
func TestListUpstreamGroups(t *testing.T) {
	c, _ := newFakeOperator(t)
	seedGatewaySecretFields(t, c, map[string]string{
		GatewayKeyUpstreamBase:    "https://active.example",
		GatewayKeyUpstreamKey:     "sk-test-active",
		PresetBaseURLKey("corp"):  "https://active.example",
		PresetAPIKeyKey("corp"):   "sk-test-active",
		PresetBaseURLKey("azure"): "https://azure.example",
		PresetAPIKeyKey("azure"):  "sk-test-azure",
		PresetBaseURLKey("半配置"):   "https://half.example", // 非法键名（中文）→ 不识别
		PresetBaseURLKey("half"):  "https://half.example", // 缺 key 键 → 半配置不可见
		"unrelated-key":           "x",
	})
	groups, active, err := c.ListUpstreamGroups(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].Alias != "azure" || groups[1].Alias != "corp" {
		t.Fatalf("组列表错（应升序且排除半配置组）: %+v", groups)
	}
	// 指纹与 baseURL 必须逐组给出（中转站场景 baseURL 恒定，指纹是唯一区分依据）
	if groups[1].BaseURL != "https://active.example" || groups[1].KeyFingerprint != KeyFingerprint("sk-test-active") {
		t.Fatalf("corp 组视图错: %+v", groups[1])
	}
	if groups[0].BaseURL != "https://azure.example" || groups[0].KeyFingerprint != KeyFingerprint("sk-test-azure") {
		t.Fatalf("azure 组视图错: %+v", groups[0])
	}
	if active != "corp" {
		t.Fatalf("activeAlias = %q, 期望 corp（生效槽取值与 corp 组一致）", active)
	}

	// 双同值组（两个别名配同一 baseURL+key）：activeAlias 必须稳定取字典序首个
	// （map 迭代序不确定，ADR 0010 承诺确定性）。多轮采样逼迫随机序暴露漂移。
	seedGatewaySecretFields(t, c, map[string]string{
		GatewayKeyUpstreamBase:    "https://dup.example",
		GatewayKeyUpstreamKey:     "sk-test-dup",
		PresetBaseURLKey("zeta"):  "https://dup.example",
		PresetAPIKeyKey("zeta"):   "sk-test-dup",
		PresetBaseURLKey("alpha"): "https://dup.example",
		PresetAPIKeyKey("alpha"):  "sk-test-dup",
	})
	for i := 0; i < 20; i++ {
		_, activeDup, err := c.ListUpstreamGroups(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if activeDup != "alpha" {
			t.Fatalf("双同值组 activeAlias = %q, 期望字典序首个 alpha（第 %d 轮）", activeDup, i+1)
		}
	}

	// 手工切换后：生效槽取值不属于任何组 → active 为空，列表不变
	seedGatewaySecretFields(t, c, map[string]string{
		GatewayKeyUpstreamBase:   "https://manual.example",
		GatewayKeyUpstreamKey:    "sk-test-manual",
		PresetBaseURLKey("corp"): "https://active.example",
		PresetAPIKeyKey("corp"):  "sk-test-active",
	})
	groups2, active2, err := c.ListUpstreamGroups(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(groups2) != 1 || groups2[0].Alias != "corp" || active2 != "" {
		t.Fatalf("手工切换后 groups=%+v active=%q, 期望 [corp] 与空 active", groups2, active2)
	}
}

// TestKeyFingerprintPinnedToGatewayVector 固定向量：与 internal/gateway/fingerprint.go
// 的实现必须是同一算法（两侧各自实现、互不依赖，靠同一组向量钉住不漂移）。
func TestKeyFingerprintPinnedToGatewayVector(t *testing.T) {
	if got := KeyFingerprint("test-key"); got != "sha256:62af8704…b0ef" {
		t.Fatalf("KeyFingerprint(test-key) = %q, 期望 sha256:62af8704…b0ef（网关侧同向量）", got)
	}
	if got := KeyFingerprint("test-upstream-key-1"); got != "sha256:68d2c873…049c" {
		t.Fatalf("KeyFingerprint(test-upstream-key-1) = %q", got)
	}
	if KeyFingerprint("a") == KeyFingerprint("b") {
		t.Fatal("不同 key 指纹不应相同")
	}
}

// TestFetchUpstreamModelsErrorClassification 错误分类（#111 验收：调用方
// 能区分凭据错误与端点不支持）：Secret 缺失 / 键缺失 / 401 / 404 / 超时。
func TestFetchUpstreamModelsErrorClassification(t *testing.T) {
	c, _ := newFakeOperator(t)
	ctx := context.Background()
	if _, err := c.FetchUpstreamModels(ctx, ""); !errors.Is(err, ErrUpstreamConfigMissing) {
		t.Fatalf("Secret 缺失期望 ErrUpstreamConfigMissing，got %v", err)
	}
	seedGatewaySecret(t, c, "https://upstream.example", "")
	if _, err := c.FetchUpstreamModels(ctx, ""); !errors.Is(err, ErrUpstreamConfigMissing) {
		t.Fatalf("键缺失期望 ErrUpstreamConfigMissing，got %v", err)
	}

	c2, _ := newFakeOperator(t)
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{"401 凭据错误", http.StatusUnauthorized, ErrUpstreamAuth},
		{"403 凭据错误", http.StatusForbidden, ErrUpstreamAuth},
		{"404 端点不支持", http.StatusNotFound, ErrUpstreamUnsupported},
		{"405 端点不支持", http.StatusMethodNotAllowed, ErrUpstreamUnsupported},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
		}))
		seedGatewaySecret(t, c2, srv.URL, "sk-test-x")
		_, err := c2.FetchUpstreamModels(ctx, "")
		srv.Close()
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v", tc.name, err)
		}
	}

	// 超时路径由 TestFetchUpstreamModelsTimeoutBudget 覆盖（ctx 截断与自身
	// deadline 同归一分类，不必等满 15s）。
}

// TestFetchUpstreamModelsTimeoutBudget 15s 预算内的超时归一（ctx 截断与
// 自身 deadline 同路径，测试用 300ms 截断即触发分类，不必等满 15s）。
func TestFetchUpstreamModelsTimeoutBudget(t *testing.T) {
	c, _ := newFakeOperator(t)
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer hang.Close()
	seedGatewaySecret(t, c, hang.URL, "sk-test-x")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := c.FetchUpstreamModels(ctx, ""); !errors.Is(err, ErrUpstreamTimeout) {
		t.Fatalf("期望 ErrUpstreamTimeout，got %v", err)
	}
}
