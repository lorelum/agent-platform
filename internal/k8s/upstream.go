package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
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

// 预置上游组键（ADR 0010）：upstream-<alias>-base-url / upstream-<alias>-api-key。
// 与 internal/gateway/secretsource.go 的 PresetBaseURLKey/PresetAPIKeyKey 单一语义
// 对齐（复制实现避免 control-plane 依赖网关进程包——ADR 0003 stdlib-only 闭包；
// 两侧各自测试钉住同一命名规则）。
const (
	gatewayPresetPrefix      = "upstream-"
	gatewayPresetBaseURLTail = "-base-url"
	gatewayPresetAPIKeyTail  = "-api-key"
)

// PresetBaseURLKey / PresetAPIKeyKey 返回预置组键名。
func PresetBaseURLKey(alias string) string {
	return gatewayPresetPrefix + alias + gatewayPresetBaseURLTail
}

// PresetAPIKeyKey 返回预置组 key 键名。
func PresetAPIKeyKey(alias string) string {
	return gatewayPresetPrefix + alias + gatewayPresetAPIKeyTail
}

// ValidUpstreamAlias 校验别名形状（ADR 0010）：别名会被拼进 Secret 键名，
// 形状不合规即拒（service 层与 storage 层同规则）。
func ValidUpstreamAlias(alias string) bool {
	if alias == "" || len(alias) > 63 {
		return false
	}
	for i := 0; i < len(alias); i++ {
		c := alias[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-':
			if i == 0 || i == len(alias)-1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// aliasFromBaseURLKey 从预置组 base-url 键名反解别名；非预置组键返回 ""。
func aliasFromBaseURLKey(key string) string {
	if !strings.HasPrefix(key, gatewayPresetPrefix) || !strings.HasSuffix(key, gatewayPresetBaseURLTail) {
		return ""
	}
	alias := strings.TrimSuffix(strings.TrimPrefix(key, gatewayPresetPrefix), gatewayPresetBaseURLTail)
	if !ValidUpstreamAlias(alias) {
		return ""
	}
	return alias
}

// 上游拉取错误分类（issue #111 验收：调用方能区分凭据错误与端点不支持）。
var (
	// ErrUpstreamConfigMissing Secret/键缺失——平台侧配置问题（503）。
	ErrUpstreamConfigMissing = errors.New("k8s: gateway upstream credentials not configured")
	// ErrUpstreamAliasNotFound 指定别名未在 Secret 中定义（键缺失或值为空）——404。
	ErrUpstreamAliasNotFound = errors.New("k8s: preset upstream alias not configured")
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

// UpstreamFetcher 上游辅助端点的窄接口（http 层测试注入 fake）。
type UpstreamFetcher interface {
	// FetchUpstreamModels 拉取模型名单；alias 为空 = 当前生效上游（生效槽凭据），
	// 非空 = 预置组 upstream-<alias>-* 凭据（未定义 → ErrUpstreamAliasNotFound）。
	FetchUpstreamModels(ctx context.Context, alias string) ([]UpstreamModel, error)
	// ListUpstreamGroups 列出预置组（含 baseURL 与 key 指纹）与当前生效组别名
	// （无匹配 = 空串）。
	ListUpstreamGroups(ctx context.Context) (groups []UpstreamGroup, activeAlias string, err error)
}

// UpstreamGroup 是一个预置上游组的非敏感视图（#156）：名字 + baseURL + key 指纹。
// 凭据明文只在网关进程与 Secret 之间流转，不经过控制面接口。
type UpstreamGroup struct {
	Alias          string `json:"alias"`
	BaseURL        string `json:"baseURL"`
	KeyFingerprint string `json:"keyFingerprint"`
}

// FetchUpstreamModels 代理拉取模型名单（#111 范围④；#146 加 alias）：读网关
// Secret 凭据 → GET {baseURL}/v1/models。凭据只进请求头，不进错误消息与
// 日志（密钥红线）。alias 空 = 生效槽（当前上游）；非空 = 预置组键。
func (c *Client) FetchUpstreamModels(ctx context.Context, alias string) ([]UpstreamModel, error) {
	baseURL := ""
	apiKey := ""
	if alias == "" {
		var err error
		baseURL, apiKey, err = c.upstreamCredentials(ctx, GatewayKeyUpstreamBase, GatewayKeyUpstreamKey,
			func() error {
				return fmt.Errorf("%w: secret %s 缺少键 %s/%s", ErrUpstreamConfigMissing, GatewaySecretName, GatewayKeyUpstreamBase, GatewayKeyUpstreamKey)
			})
		if err != nil {
			return nil, err
		}
	} else {
		if !ValidUpstreamAlias(alias) {
			return nil, fmt.Errorf("%w: alias 形状非法", ErrUpstreamAliasNotFound)
		}
		var err error
		baseURL, apiKey, err = c.upstreamCredentials(ctx, PresetBaseURLKey(alias), PresetAPIKeyKey(alias),
			func() error {
				return fmt.Errorf("%w: %s", ErrUpstreamAliasNotFound, alias)
			})
		if err != nil {
			return nil, err
		}
	}
	return fetchUpstreamModelList(ctx, baseURL, apiKey)
}

// upstreamCredentials 读 Secret 的两个键并校验非空；missingErr 由调用方给出
// （区分「生效槽未配置」与「指定别名未配置」，错误语义不同：503 vs 404）。
func (c *Client) upstreamCredentials(ctx context.Context, baseKey, keyKey string, missingErr func() error) (string, string, error) {
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, GatewaySecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", "", fmt.Errorf("%w: secret %s/%s", ErrUpstreamConfigMissing, c.namespace, GatewaySecretName)
	}
	if err != nil {
		return "", "", fmt.Errorf("get gateway secret: %w", err)
	}
	baseURL := strings.TrimSpace(string(sec.Data[baseKey]))
	apiKey := strings.TrimSpace(string(sec.Data[keyKey]))
	if baseURL == "" || apiKey == "" {
		return "", "", missingErr()
	}
	return baseURL, apiKey, nil
}

// ListUpstreamGroups 列出 Secret 中定义的预置上游组（按别名升序）与当前生效组的
// 别名（#146 / #156 / ADR 0010）：active 由「生效槽取值与某预置组完全一致」判定，
// 不持久化「上次激活了谁」——手工 PUT 切换后无匹配组，返回空串。
//
// 每组返回 baseURL 与 key 指纹：中转站场景 baseURL 恒定、套餐差别只在 key，指纹是
// 界面上区分组与对账「生效槽属于哪个组」的唯一依据；凭据明文不出接口。
func (c *Client) ListUpstreamGroups(ctx context.Context) (groups []UpstreamGroup, activeAlias string, err error) {
	sec, err := c.clientset.CoreV1().Secrets(c.namespace).Get(ctx, GatewaySecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, "", fmt.Errorf("%w: secret %s/%s", ErrUpstreamConfigMissing, c.namespace, GatewaySecretName)
	}
	if err != nil {
		return nil, "", fmt.Errorf("get gateway secret: %w", err)
	}
	activeBase := strings.TrimSpace(string(sec.Data[GatewayKeyUpstreamBase]))
	activeKey := strings.TrimSpace(string(sec.Data[GatewayKeyUpstreamKey]))
	for key := range sec.Data {
		alias := aliasFromBaseURLKey(key)
		if alias == "" {
			continue
		}
		presetBase := strings.TrimSpace(string(sec.Data[key]))
		presetKey := strings.TrimSpace(string(sec.Data[PresetAPIKeyKey(alias)]))
		if presetBase == "" || presetKey == "" {
			continue // 半配置的组不对外可见（列表只列可用组）
		}
		groups = append(groups, UpstreamGroup{
			Alias:   alias,
			BaseURL: presetBase,
			// 指纹按 TrimSpace 后的值算——与网关激活路径一致（activate 也 trim 后拷入
			// 生效槽），保证「组列表指纹 == 激活后生效槽指纹」这条对账口径成立。
			KeyFingerprint: KeyFingerprint(presetKey),
		})
		// 双同值组（两个别名配了相同的 baseURL+key）取字典序最小者：map 迭代序
		// 不确定，取「首个命中」会让 activeAlias 在两组之间漂移（ADR 0010 承诺确定）。
		if activeBase != "" && activeKey != "" && presetBase == activeBase && presetKey == activeKey {
			if activeAlias == "" || alias < activeAlias {
				activeAlias = alias
			}
		}
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Alias < groups[j].Alias })
	return groups, activeAlias, nil
}

// KeyFingerprint 返回 key 的非可逆摘要（同 internal/gateway/fingerprint.go 的算法：
// "sha256:<hex 前 8 位>…<hex 后 4 位>"）——网关与 CP 各自持有一份实现（不共享包是为
// 守住 ADR 0003 的 stdlib-only 依赖闭包），两侧测试用同一组固定向量钉住不漂移。
// 口径：对传给本函数的值直接取摘要（调用方按 TrimSpace 后的值传入）。
func KeyFingerprint(key string) string {
	sum := sha256.Sum256([]byte(key))
	hex := fmt.Sprintf("%x", sum)
	return "sha256:" + hex[:8] + "…" + hex[len(hex)-4:]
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
