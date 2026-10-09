package gateway

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// DefaultMaxBodyBytes = 32m：codex 请求体携带完整会话上下文，Go 默认无限制
// 但历史 nginx 基线（已退役）即按 32m 定容，沿用该容量口径。
const DefaultMaxBodyBytes int64 = 32 << 20

// ConfigSnapshot 是某一刻的完整生效配置：构造后不可变。
// 请求入口捕获后全程只读——这是「在途请求持旧配置完成」的机制本体；
// 替换 = 构造新快照 + atomic store（见 store.go），绝不原地修改。
type ConfigSnapshot struct {
	Generation      uint64
	ResourceVersion string        // Version of the complete Secret used for this publication, not watch cursor.
	adminToken      string        // Kept in the same immutable snapshot as the upstream pair.
	UpstreamOrigin  *url.URL      // responses 槽；已校验 origin-only：scheme+host[:port]，无 path/query/fragment/userinfo
	UpstreamAPIKey  string        // 原始字节（不 trim；指纹与注入上游的值同源）
	Chat, Messages  *UpstreamSlot // 可缺省的新槽（ADR 0021 §1）；nil = 未配置
	MaxBodyBytes    int64
	LoadedAt        time.Time
}

// UpstreamSlot 是一个协议生效槽的已校验取值。
type UpstreamSlot struct {
	Origin *url.URL
	APIKey string
}

// slot 返回协议生效槽；ok=false 表示未配置（responses 恒配置）。
func (s *ConfigSnapshot) slot(p Protocol) (UpstreamSlot, bool) {
	var opt *UpstreamSlot
	switch p {
	case ProtocolResponses:
		return UpstreamSlot{Origin: s.UpstreamOrigin, APIKey: s.UpstreamAPIKey}, true
	case ProtocolChat:
		opt = s.Chat
	case ProtocolMessages:
		opt = s.Messages
	}
	if opt == nil {
		return UpstreamSlot{}, false
	}
	return *opt, true
}

// UpstreamMatrixPolicy 是上游目标矩阵（ADR 0004，#193 迁移修订）：端口矩阵 +
// 部署地址类别矩阵，与 egress NetworkPolicy 同源冻结——校验即契约，配置面
// 不接受部署网络外的目标。零值 = 生产矩阵（fail-closed 默认）：
//   - 端口：http 仅显式 :3000（#193 迁移后 = 集群内中转 Service 语义）；
//     https 仅默认/显式 443（显式 :443 规范化为裸 host，二者等价）
//   - 地址类别：IPv6 literal（含 IPv4-mapped ::ffff:x，Is4 为假）一律拒绝
//     （IPv4-only）；https 的 IPv4 literal 须公网单播，私网/环回/链路本地/
//     组播/未指定/广播拒绝（对应 NP except）；http 仅接受域名形态——集群
//     内上游经 Service DNS 寻址（NP 按目标 pod selector 放行，无 ipBlock
//     规则），http IP literal 一律拒绝
//
// 域名不做校验期判定（解析结果随时间变化）：实际目的 IP 由 NP 连接期强制；
// 「公网域名解析到私网地址」是明示的残留缺口（ADR 0004）。
// 测试注入 Permissive=true 以接纳 httptest（随机端口 + 127.0.0.1）——仅逃逸
// 矩阵，origin-only / userinfo / path / query / fragment 检查仍然全部生效。
type UpstreamMatrixPolicy struct {
	Permissive bool
}

// ipv4Broadcast：255.255.255.255，netip 无类别判定，显式拒绝。
var ipv4Broadcast = netip.MustParseAddr("255.255.255.255")

// ValidateUpstreamOrigin 校验并规范化 origin-only 上游地址（fail-closed，Issue #66）：
// 仅 http/https；host 非空；拒绝 userinfo、非空 path、query、fragment；
// 端口与地址类别按生产矩阵（见 UpstreamMatrixPolicy，ADR 0004）。
// 裸尾斜杠（"http://h:3000/"）视作 origin，规范化为无 path。
// 网关对入站 path/query 原样透传，因此上游地址带 path 会产生 /v1/v1 类事故——
// 在校验期拒绝，而不是靠拼接规则容错。
// validateUpstreamOrigin 按给定矩阵策略校验（策略语义见 UpstreamMatrixPolicy）。
func validateUpstreamOrigin(raw string, matrix UpstreamMatrixPolicy) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("upstream URL 解析失败: %w", err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return nil, fmt.Errorf("upstream URL scheme 必须是 http/https: %q", u.Scheme)
	}
	if u.Host == "" || u.Hostname() == "" {
		// Host 非空不代表 hostname 非空（"http://:3000" 的 Host 是 ":3000"）——
		// 空 hostname 会构造无有效上游的配置，fail-closed（评审 F2）
		return nil, fmt.Errorf("upstream URL host 不能为空")
	}
	if strings.HasSuffix(u.Host, ":") {
		// 显式空端口（"https://h:"）拒绝（评审 R4 F2）：url.Parse 对它返回
		// Port()==""，与「省略端口」不可区分，但 String() 会保留尾冒号——
		// 端口矩阵的合法形态只有「无冒号」与「冒号+端口」，不含「冒号+空」。
		// 语法级检查，Permissive 也不跳过；IPv6 形态（"[::1]:"）已被 IPv6 拒绝拦下。
		return nil, fmt.Errorf("upstream URL 端口为空（显式尾冒号不接受：省略端口或写全端口）")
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
	if !matrix.Permissive {
		// 地址类别矩阵（ADR 0004，与 NP 同源冻结）。先于端口矩阵：
		// IPv6 literal 在 :443 规范化（Hostname() 去方括号会构造非法 Host）之前拒绝。
		// 用 netip 而非 ip.To4()：IPv4-mapped IPv6（::ffff:8.8.8.8）Is4 为假，
		// 仍按 IPv6 literal 拒绝——否则 IPv4-only 契约可被映射表示绕过（评审 F3）。
		if addr, err := netip.ParseAddr(u.Hostname()); err == nil {
			if !addr.Is4() {
				return nil, fmt.Errorf("上游 IPv6 literal 不受支持（ADR 0004：IPv4-only，含 IPv4-mapped 表示）")
			}
			private := addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() ||
				addr.IsMulticast() || addr.IsUnspecified() || addr == ipv4Broadcast
			// https：公网单播放行，其余拒绝；http：仅域名形态（集群内中转
			// Service，NP 按目标 pod selector 放行，无 ipBlock 规则）——IP
			// literal 一律拒绝，保持校验即契约（#193 迁移修订）
			allowed := u.Scheme == "https" && !private
			if !allowed {
				return nil, fmt.Errorf("上游 IP literal 在部署放行矩阵外（http 仅集群内中转 Service 域名形态；https 仅公网，私网/环回/链路本地对应 NP except，ADR 0004）")
			}
		}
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
func buildSnapshot(fields map[string][]byte, generation uint64, maxBody int64, now time.Time, matrix UpstreamMatrixPolicy) (*ConfigSnapshot, string, error) {
	origin, err := validateUpstreamOrigin(string(fields[SecretKeyUpstreamBaseURL]), matrix)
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
	chat, err := optionalSlot(fields, ProtocolChat, matrix)
	if err != nil {
		return nil, "", err
	}
	messages, err := optionalSlot(fields, ProtocolMessages, matrix)
	if err != nil {
		return nil, "", err
	}
	return &ConfigSnapshot{
		Generation:     generation,
		UpstreamOrigin: origin,
		UpstreamAPIKey: apiKey,
		Chat:           chat,
		Messages:       messages,
		MaxBodyBytes:   maxBody,
		LoadedAt:       now,
	}, adminToken, nil
}

// optionalSlot 解析可缺省的新槽：两键都缺省（或为空）= 未配置；其余情况按
// responses 槽同一规则校验，只配一半或取值非法即报错（启动拒绝、热载保留 LKG）。
func optionalSlot(fields map[string][]byte, p Protocol, matrix UpstreamMatrixPolicy) (*UpstreamSlot, error) {
	baseKey, keyKey := p.slotKeys()
	base, key := string(fields[baseKey]), string(fields[keyKey])
	if base == "" && key == "" {
		return nil, nil
	}
	origin, err := validateUpstreamOrigin(base, matrix)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", baseKey, err)
	}
	if err := ValidateUpstreamAPIKey(key); err != nil {
		return nil, fmt.Errorf("%s: %w", keyKey, err)
	}
	return &UpstreamSlot{Origin: origin, APIKey: key}, nil
}

// slotMatches 判定 Secret 字段中的协议槽是否等于 want（configured=false 表示期望未配置）。
// URL 经 origin-only 规范化后比较（容忍裸尾斜杠、显式 :443），key 按原始字节比较。
func slotMatches(fields map[string][]byte, p Protocol, want UpstreamSlot, configured bool, matrix UpstreamMatrixPolicy) bool {
	baseKey, keyKey := p.slotKeys()
	base, key := string(fields[baseKey]), string(fields[keyKey])
	if !configured {
		return base == "" && key == ""
	}
	if key != want.APIKey {
		return false
	}
	if base == want.Origin.String() {
		return true
	}
	u, err := validateUpstreamOrigin(base, matrix)
	return err == nil && u.String() == want.Origin.String()
}
