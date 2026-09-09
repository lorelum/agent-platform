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

// UpstreamPortPolicy 是上游端口矩阵（ADR 0004）：配置面接受的目标端口与
// egress NetworkPolicy 放行的目标端口冻结为同一矩阵——校验即契约，配置面
// 不接受网络面不可达的上游。
// 零值 = 生产矩阵（fail-closed 默认）：
//   - http 仅显式 :3000（集群内 legacy 中转 new-api，ADR 0004 唯一 http 例外）
//   - https 仅默认 443（显式 :443 规范化为裸 host，二者等价）
//
// 测试注入 AllowAnyPort=true 以接纳 httptest 随机端口上游（仅逃逸端口矩阵，
// origin-only / userinfo / path / query / fragment 检查仍然全部生效）。
type UpstreamPortPolicy struct {
	AllowAnyPort bool
}

// ValidateUpstreamOrigin 校验并规范化 origin-only 上游地址（fail-closed，Issue #66）：
// 仅 http/https；host 非空；拒绝 userinfo、非空 path、query、fragment；
// 端口按生产矩阵（见 UpstreamPortPolicy，ADR 0004）。
// 裸尾斜杠（"http://h:3000/"）视作 origin，规范化为无 path。
// 网关对入站 path/query 原样透传，因此上游地址带 path 会产生 /v1/v1 类事故——
// 在校验期拒绝，而不是靠拼接规则容错。
func ValidateUpstreamOrigin(raw string) (*url.URL, error) {
	return validateUpstreamOrigin(raw, UpstreamPortPolicy{})
}

// validateUpstreamOrigin 按给定端口策略校验（策略语义见 UpstreamPortPolicy）。
func validateUpstreamOrigin(raw string, ports UpstreamPortPolicy) (*url.URL, error) {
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
	if !ports.AllowAnyPort {
		// 端口矩阵（ADR 0004，与 egress NetworkPolicy 同源冻结）：
		// http 仅 :3000（legacy 中转）；https 仅默认 443，显式 :443 规范化为裸 host
		// （"https://h:443" ≡ "https://h"，echo 去重与配置展示取同一规范形）。
		port := u.Port()
		switch {
		case u.Scheme == "http" && port != "3000":
			return nil, fmt.Errorf("http 上游端口必须是 3000（ADR 0004：http 仅限集群内 legacy 中转），got %q", portDisplayName(port))
		case u.Scheme == "https" && port != "" && port != "443":
			return nil, fmt.Errorf("https 上游端口必须是 443（ADR 0004），got %q", portDisplayName(port))
		case u.Scheme == "https" && port == "443":
			u.Host = u.Hostname() // 显式 443 规范化掉：String() 与裸 host 一致
		}
	}
	u.Path, u.RawPath = "", ""
	return u, nil
}

// portDisplayName：空端口展示为「(默认)」而非空串，错误信息可自解释。
func portDisplayName(port string) string {
	if port == "" {
		return "(默认)"
	}
	return port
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
func buildSnapshot(fields map[string][]byte, generation uint64, maxBody int64, now time.Time, ports UpstreamPortPolicy) (*ConfigSnapshot, string, error) {
	origin, err := validateUpstreamOrigin(string(fields[SecretKeyUpstreamBaseURL]), ports)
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
