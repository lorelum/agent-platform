package gateway

import (
	"context"
	"errors"
)

// Secret 自有的三个键（ADR 0003）：由 bootstrap-secrets.sh 在集群侧创建。
const (
	SecretKeyUpstreamBaseURL = "upstream-base-url"
	SecretKeyUpstreamAPIKey  = "upstream-api-key"
	SecretKeyAdminToken      = "admin-token"
)

// Protocol 是 ADR 0021 §1 的固定三协议组，每组一个生效槽，共用一个快照与 generation。
type Protocol string

const (
	ProtocolResponses Protocol = "responses"
	ProtocolChat      Protocol = "chat"
	ProtocolMessages  Protocol = "messages"
)

// protocols 是全部协议组（遍历顺序固定）。
var protocols = [...]Protocol{ProtocolResponses, ProtocolChat, ProtocolMessages}

func parseProtocol(s string) (Protocol, bool) {
	for _, p := range protocols {
		if string(p) == s {
			return p, true
		}
	}
	return "", false
}

// slotKeys 返回协议生效槽的 Secret 键。responses 沿用 ADR 0003 原键（零迁移）；
// 新槽为 <protocol>-upstream-base-url / -api-key——不以预置组前缀 "upstream-"
// 开头，不会被解析成预置组，任何合法别名的组键也不会等于新槽键。
func (p Protocol) slotKeys() (baseURLKey, apiKeyKey string) {
	if p == ProtocolResponses {
		return SecretKeyUpstreamBaseURL, SecretKeyUpstreamAPIKey
	}
	return string(p) + "-" + SecretKeyUpstreamBaseURL, string(p) + "-" + SecretKeyUpstreamAPIKey
}

// 预置上游组键（ADR 0010）：upstream-<alias>-base-url / upstream-<alias>-api-key，
// 可选键、网关独占布局解释；CP只经管理面读脱敏结果（#212）。
const (
	presetBaseURLPrefix = "upstream-"
	presetBaseURLSuffix = "-base-url"
	presetAPIKeySuffix  = "-api-key"
)

// PresetBaseURLKey / PresetAPIKeyKey 返回别名的预置组键名。
func PresetBaseURLKey(alias string) string {
	return presetBaseURLPrefix + alias + presetBaseURLSuffix
}

// PresetAPIKeyKey 返回别名的预置 key 键名。
func PresetAPIKeyKey(alias string) string {
	return presetBaseURLPrefix + alias + presetAPIKeySuffix
}

// ValidUpstreamAlias 校验别名形状（ADR 0010：^[a-z0-9]([a-z0-9-]*[a-z0-9])?$，<=63）——
// 别名会被拼进 Secret 键名，形状不合规即拒（含路径穿越形状的输入）。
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

// ErrUpstreamAliasNotFound —— 预置组未定义（键缺失或值为空）；管理面映射 404。
var ErrUpstreamAliasNotFound = errors.New("gateway: preset upstream alias not found")

// ErrUpstreamGroupConflict —— 组名占位冲突：改名目标已存在，或 PUT 的整对取值与
// 另一组全等（ADR 0010 的不变式「整对值唯一」）；管理面映射 409，报文点名冲突组，
// 不含任何凭据值。
var ErrUpstreamGroupConflict = errors.New("gateway: upstream group conflict")

// ErrUpstreamConfigInvalid —— 预置组取值非法（origin 形状 / key 校验不过）。
// 管理面映射 400：是集群侧配置错误，不是请求方错误，但同样是「不能生效」。
var ErrUpstreamConfigInvalid = errors.New("gateway: preset upstream config invalid")

// ErrSecretNotFound —— Get 时 Secret 不存在（启动时 fail-closed 报错；
// relist 时转译为 DELETED 语义：保留 last-known-good 继续服务）。
var ErrSecretNotFound = errors.New("secret not found")

// ErrWatchGone —— watch 的 resourceVersion 已过期（HTTP 410），需立即 relist。
var ErrWatchGone = errors.New("watch resourceVersion gone")

// ErrSecretConflict —— PATCH 携带的 resourceVersion 前置条件与 apiserver 当前值
// 不一致（409）：读-判-写窗口内发生了并发外部写。上层可据此重读重判或报冲突
// （#186 预置组并发契约；生效槽写回不使用前置条件，不受影响）。
var ErrSecretConflict = errors.New("secret resourceVersion conflict")

// SecretData 是 Secret 的原始字段字节（未校验；校验与快照构造在 Store controller）。
type SecretData struct {
	Fields map[string][]byte
}

// EventType —— watch 事件五类，显式处理（ADR 0003：未知类型不得静默吞）。
type EventType string

const (
	EventAdded    EventType = "ADDED"
	EventModified EventType = "MODIFIED"
	EventDeleted  EventType = "DELETED"
	EventBookmark EventType = "BOOKMARK"
	EventError    EventType = "ERROR"
)

// Event 是一次 Secret watch 事件；RV 为 apiserver resourceVersion（LWW 判据）。
// Reason 只放非敏感信息（键名/错误码），绝不放字段值。
// Relist 标记该事件由断线重连后的单对象 GET 合成（非 watch 流内事件）——
// Store 用它区分「relist 收敛覆盖内存」（静默回滚观测面）与普通流内变更。
type Event struct {
	Type   EventType
	RV     string
	Data   SecretData
	Reason string
	Relist bool
}

// SecretStore 抽象配置来源（Issue #66）：
//   - Get：单对象读（初始加载与 relist）；
//   - Watch：从 sinceRV 起向 events 推送事件，阻塞至 ctx 取消或出错返回
//     （重连退避与 410 relist 由 Store 的 watch 循环负责）；
//   - Patch：JSON Merge Patch：set 写键、remove 删键（同一请求内完成，改名 =
//     增新键 + 删旧键，不存在只改一半的中间态），返回已确认的完整 Secret 与 resourceVersion。
//     preconditionRV 非空时作为乐观并发前置条件（merge-patch 携带
//     metadata.resourceVersion，与 apiserver 当前值不一致即 409 →
//     ErrSecretConflict，本次写入不落盘）；空串 = 不带前置条件（生效槽
//     写回路径，LWW 语义不变）。
type SecretStore interface {
	Get(ctx context.Context) (SecretData, string, error)
	Watch(ctx context.Context, sinceRV string, events chan<- Event) error
	Patch(ctx context.Context, set map[string][]byte, remove []string, preconditionRV string) (SecretData, string, error)
}

// ErrSecretWriteRejected means a write was definitively rejected before commitment.
// Other transport/server/response errors do not prove that a write did not happen.
var ErrSecretWriteRejected = errors.New("secret write rejected")
