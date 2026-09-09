package gateway

import (
	"fmt"
	"net/url"
	"strings"
	"time"
)

// DefaultMaxBodyBytes 对齐 nginx 基线 client_max_body_size 32m
// （codex 请求体携带完整会话上下文，默认 1m 会 413，见 nginx.conf.template）。
const DefaultMaxBodyBytes int64 = 32 << 20

// ConfigSnapshot 是某一刻的完整生效配置：构造后不可变。
// 请求入口捕获后全程只读——这是「在途请求持旧配置完成」的机制本体；
// 替换 = 构造新快照 + atomic store（见 store.go），绝不原地修改。
type ConfigSnapshot struct {
	Generation     uint64
	UpstreamOrigin *url.URL // 已校验 origin-only：scheme+host[:port]，无 path/query/fragment/userinfo
	UpstreamAPIKey string   // 原始字节（不 trim；指纹与注入上游的值同源）
	MaxBodyBytes   int64
	LoadedAt       time.Time
}

// ValidateUpstreamOrigin 校验并规范化 origin-only 上游地址（fail-closed，Issue #66）：
// 仅 http/https；host 非空；拒绝 userinfo、非空 path、query、fragment。
// 裸尾斜杠（"http://h:3000/"）视作 origin，规范化为无 path。
// 网关对入站 path/query 原样透传，因此上游地址带 path 会产生 /v1/v1 类事故——
// 在校验期拒绝，而不是靠拼接规则容错。
func ValidateUpstreamOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("upstream URL 解析失败: %w", err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return nil, fmt.Errorf("upstream URL scheme 必须是 http/https: %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("upstream URL host 不能为空")
	}
	if u.User != nil {
		return nil, fmt.Errorf("upstream URL 不允许携带 userinfo")
	}
	if u.Path != "" && u.Path != "/" {
		return nil, fmt.Errorf("upstream URL 不允许携带 path（origin-only，入站路径原样透传）: %q", u.Path)
	}
	if u.RawQuery != "" || u.ForceQuery {
		return nil, fmt.Errorf("upstream URL 不允许携带 query")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return nil, fmt.Errorf("upstream URL 不允许携带 fragment")
	}
	u.Path, u.RawPath = "", ""
	return u, nil
}

// ValidateUpstreamAPIKey 校验上游 key：非空、首尾无空白。
// 按原始字节使用（不 trim）——指纹与注入上游的值必须同源，否则运维对不上账。
func ValidateUpstreamAPIKey(key string) error { return validateSecretString("upstream API key", key) }

// ValidateAdminToken 校验 admin token：同上纪律。
func ValidateAdminToken(tok string) error { return validateSecretString("admin token", tok) }

func validateSecretString(name, v string) error {
	if v == "" {
		return fmt.Errorf("%s 不能为空", name)
	}
	if strings.TrimSpace(v) != v {
		return fmt.Errorf("%s 首尾含空白（按原始字节使用，拒绝而非自动 trim）", name)
	}
	return nil
}

// buildSnapshot 从 Secret 原始字段构造快照；任一字段非法即报错（fail-closed）。
// 错误只含键名与原因，绝不含字段值。返回的 adminToken 独立于数据面快照
// （admin token 不参与代理，但缺失即配置不完整，同样 fail-closed）。
func buildSnapshot(fields map[string][]byte, generation uint64, maxBody int64, now time.Time) (*ConfigSnapshot, string, error) {
	origin, err := ValidateUpstreamOrigin(string(fields[SecretKeyUpstreamBaseURL]))
	if err != nil {
		return nil, "", err
	}
	apiKey := string(fields[SecretKeyUpstreamAPIKey])
	if err := ValidateUpstreamAPIKey(apiKey); err != nil {
		return nil, "", err
	}
	adminToken := string(fields[SecretKeyAdminToken])
	if err := ValidateAdminToken(adminToken); err != nil {
		return nil, "", err
	}
	return &ConfigSnapshot{
		Generation:     generation,
		UpstreamOrigin: origin,
		UpstreamAPIKey: apiKey,
		MaxBodyBytes:   maxBody,
		LoadedAt:       now,
	}, adminToken, nil
}
