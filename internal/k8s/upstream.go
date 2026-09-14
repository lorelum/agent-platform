package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// 网关上游凭据所在的集群 Secret（ADR 0003；由 bootstrap-secrets.sh 创建，
// 值只在集群侧——密钥红线）。键名与 internal/gateway/secretsource.go 单一
// 语义对齐（复制常量避免 control-plane 依赖网关进程包）。
const (
	GatewaySecretName      = "llm-gateway-secrets"
	GatewayKeyUpstreamBase = "upstream-base-url"
	GatewayKeyUpstreamKey  = "upstream-api-key"
	upstreamModelsTimeout  = 15 * time.Second
	upstreamResponseLimit  = 1 << 20 // /v1/models 名单响应上限 1MiB
)

// 上游拉取错误分类（issue #111 验收：调用方能区分凭据错误与端点不支持）。
var (
	// ErrUpstreamConfigMissing Secret/键缺失——平台侧配置问题（503）。
	ErrUpstreamConfigMissing = errors.New("k8s: gateway upstream credentials not configured")
	// ErrUpstreamAuth 上游 401/403——凭据无效（401 类）。
	ErrUpstreamAuth = errors.New("k8s: upstream rejected credentials")
	// ErrUpstreamUnsupported 上游 404/405——端点不暴露 /v1/models。
	ErrUpstreamUnsupported = errors.New("k8s: upstream does not expose /v1/models")
	// ErrUpstreamTimeout 上游超时（15s 上限内未返回）。
	ErrUpstreamTimeout = errors.New("k8s: upstream models request timed out")
	// ErrUpstreamUnreachable 其他上游失败（网络错 / 5xx / 响应非法）。
	ErrUpstreamUnreachable = errors.New("k8s: upstream models request failed")
)

// UpstreamModel 上游名单的单条模型（OpenAI /v1/models 兼容形态的最小投影）。
type UpstreamModel struct {
	ID string `json:"id"`
}

// UpstreamFetcher catalog 辅助端点的窄接口（http 层测试注入 fake）。
type UpstreamFetcher interface {
	FetchUpstreamModels(ctx context.Context) ([]UpstreamModel, error)
}

// FetchUpstreamModels 代理拉取当前上游的模型名单（#111 范围④）：读网关
// Secret 凭据 → GET {baseURL}/v1/models。凭据只进请求头，不进错误消息与
// 日志（密钥红线）。上游凭据当前值即网关当前上游——v1 只支持查当前上游。
func (c *Client) FetchUpstreamModels(ctx context.Context) ([]UpstreamModel, error) {
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, GatewaySecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: secret %s/%s", ErrUpstreamConfigMissing, c.namespace, GatewaySecretName)
	}
	if err != nil {
		return nil, fmt.Errorf("get gateway secret: %w", err)
	}
	baseURL := strings.TrimSpace(string(sec.Data[GatewayKeyUpstreamBase]))
	apiKey := strings.TrimSpace(string(sec.Data[GatewayKeyUpstreamKey]))
	if baseURL == "" || apiKey == "" {
		return nil, fmt.Errorf("%w: secret %s 缺少键 %s/%s", ErrUpstreamConfigMissing, GatewaySecretName, GatewayKeyUpstreamBase, GatewayKeyUpstreamKey)
	}
	return fetchUpstreamModelList(ctx, baseURL, apiKey)
}

func fetchUpstreamModelList(ctx context.Context, baseURL, apiKey string) ([]UpstreamModel, error) {
	reqCtx, cancel := context.WithTimeout(ctx, upstreamModelsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v1/models", nil)
	if err != nil {
		return nil, fmt.Errorf("build upstream models request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || reqCtx.Err() != nil {
			return nil, fmt.Errorf("%w: %v", ErrUpstreamTimeout, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrUpstreamUnreachable, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("%w: http %d", ErrUpstreamAuth, resp.StatusCode)
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		return nil, fmt.Errorf("%w: http %d", ErrUpstreamUnsupported, resp.StatusCode)
	default:
		return nil, fmt.Errorf("%w: http %d", ErrUpstreamUnreachable, resp.StatusCode)
	}

	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, upstreamResponseLimit)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUpstreamUnreachable, err)
	}
	models := make([]UpstreamModel, 0, len(doc.Data))
	for _, m := range doc.Data {
		if id := strings.TrimSpace(m.ID); id != "" {
			models = append(models, UpstreamModel{ID: id})
		}
	}
	if len(models) == 0 {
		return nil, fmt.Errorf("%w: response has no model ids", ErrUpstreamUnreachable)
	}
	return models, nil
}

// Compile-time: Client 满足 UpstreamFetcher（装配不必显式断言）。
var _ UpstreamFetcher = (*Client)(nil)
