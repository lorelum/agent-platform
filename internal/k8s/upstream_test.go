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
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: GatewaySecretName, Namespace: "agents"}, Data: map[string][]byte{}}
	if baseURL != "" {
		sec.Data[GatewayKeyUpstreamBase] = []byte(baseURL)
	}
	if apiKey != "" {
		sec.Data[GatewayKeyUpstreamKey] = []byte(apiKey)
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

	models, err := c.FetchUpstreamModels(context.Background())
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

// TestFetchUpstreamModelsErrorClassification 错误分类（#111 验收：调用方
// 能区分凭据错误与端点不支持）：Secret 缺失 / 键缺失 / 401 / 404 / 超时。
func TestFetchUpstreamModelsErrorClassification(t *testing.T) {
	c, _ := newFakeOperator(t)
	ctx := context.Background()
	if _, err := c.FetchUpstreamModels(ctx); !errors.Is(err, ErrUpstreamConfigMissing) {
		t.Fatalf("Secret 缺失期望 ErrUpstreamConfigMissing，got %v", err)
	}
	seedGatewaySecret(t, c, "https://upstream.example", "")
	if _, err := c.FetchUpstreamModels(ctx); !errors.Is(err, ErrUpstreamConfigMissing) {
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
		_, err := c2.FetchUpstreamModels(ctx)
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
	if _, err := c.FetchUpstreamModels(ctx); !errors.Is(err, ErrUpstreamTimeout) {
		t.Fatalf("期望 ErrUpstreamTimeout，got %v", err)
	}
}
