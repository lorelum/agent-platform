package gateway

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Secret 自有的三个键（ADR 0003）：由 bootstrap-secrets.sh 在集群侧创建。
const (
	SecretKeyUpstreamBaseURL = "upstream-base-url"
	SecretKeyUpstreamAPIKey  = "upstream-api-key"
	SecretKeyAdminToken      = "admin-token"
)

// 预置上游组键（ADR 0010）：upstream-<alias>-base-url / upstream-<alias>-api-key，
// 可选键、集群侧维护；激活 = 把这一对值拷入上面的生效槽。同一命名规则在
// control-plane 侧有一份等价实现（internal/k8s/upstream.go，注释对齐），
// 两侧各自测试钉住——不共享包是为了守住 ADR 0003 的 stdlib-only 依赖闭包。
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
type Event struct {
	Type   EventType
	RV     string
	Data   SecretData
	Reason string
}

// SecretStore 抽象配置来源（Issue #66）：
//   - Get：单对象读（初始加载与 relist）；
//   - Watch：从 sinceRV 起向 events 推送事件，阻塞至 ctx 取消或出错返回
//     （重连退避与 410 relist 由 Store 的 watch 循环负责）；
//   - Patch：JSON Merge Patch：set 写键、remove 删键（同一请求内完成，改名 =
//     增新键 + 删旧键，不存在只改一半的中间态），返回新 resourceVersion。
type SecretStore interface {
	Get(ctx context.Context) (SecretData, string, error)
	Watch(ctx context.Context, sinceRV string, events chan<- Event) error
	Patch(ctx context.Context, set map[string][]byte, remove []string) (string, error)
}

// FakeSecretStore 是内存版 SecretStore（单元 A 测试专用，不碰网络）。
// rv 单调递增模拟 apiserver resourceVersion；watcher 收到 patch 的 echo，
// ExternalPatch/ExternalDelete/Emit 模拟外部事件。
// 事件投递保序（rv 序 FIFO，同真实 watch 流）：deliverMu 在释放 f.mu 之前
// 获取，投递权顺序与 rv 递增顺序一致——并发 goroutine 投递会让 echo 越过
// 后续外部写入，曾致 TestLWWExternalWinsWhenWrittenLater 在 -race 下随机失败。
type FakeSecretStore struct {
	mu       sync.Mutex
	fields   map[string][]byte
	rv       int
	deleted  bool
	watchers map[*fakeWatcher]struct{}

	deliverMu sync.Mutex // 事件投递串行化（获取顺序 = rv 顺序，见上）

	patchErr error // 一次性故障
	getErr   error // 一次性故障
	watchErr error // 一次性故障

	// OnPatchEnter 非空时，每次 Patch 进入时发一个信号（非阻塞）——
	// 用于测试「PUT 202 已返回而写回仍 pending」的窗口。
	OnPatchEnter chan struct{}
	// BlockPatch 非空时，Patch 阻塞直到该 chan 关闭（测试用）。
	BlockPatch chan struct{}
	// DelayGet 非空时，Get 先等待该时长（或 ctx 取消）——BootTimeout 测试用。
	DelayGet time.Duration

	watchCalls atomic.Int32
}

type fakeWatcher struct {
	ch   chan<- Event
	done chan struct{}
}

// NewFakeSecretStore 用初始字段构造（字段在 rv=1 上）。
func NewFakeSecretStore(fields map[string]string) *FakeSecretStore {
	f := &FakeSecretStore{fields: map[string][]byte{}, watchers: map[*fakeWatcher]struct{}{}}
	for k, v := range fields {
		f.fields[k] = []byte(v)
	}
	f.rv = 1
	return f
}

// Get implements SecretStore.
func (f *FakeSecretStore) Get(ctx context.Context) (SecretData, string, error) {
	if f.DelayGet > 0 {
		select {
		case <-time.After(f.DelayGet):
		case <-ctx.Done():
			return SecretData{}, "", ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		err := f.getErr
		f.getErr = nil
		return SecretData{}, "", err
	}
	if f.deleted {
		return SecretData{}, strconv.Itoa(f.rv), ErrSecretNotFound
	}
	return SecretData{Fields: copyBytes(f.fields)}, strconv.Itoa(f.rv), nil
}

// Patch implements SecretStore.
func (f *FakeSecretStore) Patch(ctx context.Context, set map[string][]byte, remove []string) (string, error) {
	f.mu.Lock()
	if f.patchErr != nil {
		err := f.patchErr
		f.patchErr = nil
		f.mu.Unlock()
		return "", err
	}
	if f.OnPatchEnter != nil {
		select {
		case f.OnPatchEnter <- struct{}{}:
		default:
		}
	}
	if f.BlockPatch != nil {
		<-f.BlockPatch
	}
	for k, v := range set {
		f.fields[k] = append([]byte(nil), v...)
	}
	for _, k := range remove {
		delete(f.fields, k)
	}
	f.rv++
	rv := strconv.Itoa(f.rv)
	data := SecretData{Fields: copyBytes(f.fields)}
	deleted := f.deleted
	ws := f.snapshotWatchersLocked()
	if deleted {
		f.mu.Unlock()
		return rv, nil
	}
	f.orderedDeliverLocked(ws, Event{Type: EventModified, RV: rv, Data: data})
	return rv, nil
}

// Watch implements SecretStore：注册 watcher 后阻塞至 ctx 取消。
func (f *FakeSecretStore) Watch(ctx context.Context, sinceRV string, events chan<- Event) error {
	f.mu.Lock()
	f.watchCalls.Add(1)
	if f.watchErr != nil {
		err := f.watchErr
		f.watchErr = nil
		f.mu.Unlock()
		return err
	}
	w := &fakeWatcher{ch: events, done: make(chan struct{})}
	f.watchers[w] = struct{}{}
	f.mu.Unlock()

	<-ctx.Done()

	f.mu.Lock()
	delete(f.watchers, w)
	f.mu.Unlock()
	close(w.done)
	return ctx.Err()
}

// ExternalPatch 模拟外部 kubectl patch（不经网关，rv 递增并通知 watcher）。
func (f *FakeSecretStore) ExternalPatch(fields map[string]string) {
	f.mu.Lock()
	for k, v := range fields {
		f.fields[k] = []byte(v)
	}
	f.rv++
	rv := strconv.Itoa(f.rv)
	data := SecretData{Fields: copyBytes(f.fields)}
	ws := f.snapshotWatchersLocked()
	f.orderedDeliverLocked(ws, Event{Type: EventModified, RV: rv, Data: data})
}

// ExternalDelete 模拟 Secret 被删除。
func (f *FakeSecretStore) ExternalDelete() {
	f.mu.Lock()
	f.deleted = true
	f.rv++
	rv := strconv.Itoa(f.rv)
	ws := f.snapshotWatchersLocked()
	f.orderedDeliverLocked(ws, Event{Type: EventDeleted, RV: rv})
}

// ExternalRestore 恢复 Secret 并应用字段（delete 后恢复场景）。
func (f *FakeSecretStore) ExternalRestore(fields map[string]string) {
	f.mu.Lock()
	f.deleted = false
	f.mu.Unlock()
	f.ExternalPatch(fields)
}

// Emit 注入任意事件（BOOKMARK/ERROR/非法内容等场景）。
func (f *FakeSecretStore) Emit(ev Event) {
	f.mu.Lock()
	ws := f.snapshotWatchersLocked()
	f.orderedDeliverLocked(ws, ev)
}

// FailNextPatch / FailNextGet / FailNextWatch 注入一次性故障。
func (f *FakeSecretStore) FailNextPatch(err error) { f.mu.Lock(); f.patchErr = err; f.mu.Unlock() }
func (f *FakeSecretStore) FailNextGet(err error)   { f.mu.Lock(); f.getErr = err; f.mu.Unlock() }
func (f *FakeSecretStore) FailNextWatch(err error) { f.mu.Lock(); f.watchErr = err; f.mu.Unlock() }

// WatchCallCount 返回 Watch 建立次数（重连测试）。
func (f *FakeSecretStore) WatchCallCount() int32 { return f.watchCalls.Load() }

// WatcherCount 返回当前已注册的 watcher 数（测试等待 watch 建立后再注入事件）。
func (f *FakeSecretStore) WatcherCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.watchers)
}

func (f *FakeSecretStore) snapshotWatchersLocked() []*fakeWatcher {
	ws := make([]*fakeWatcher, 0, len(f.watchers))
	for w := range f.watchers {
		ws = append(ws, w)
	}
	return ws
}

// orderedDeliverLocked 按 rv 序投递事件。调用方必须持 f.mu；本方法在取得
// deliverMu 之后才释放 f.mu——多个发布者（Patch echo / 外部写入）因此按
// rv 递增顺序依次获得投递权，与真实 watch 流的 FIFO 语义一致。
// 阻塞发送到 watcher channel（容量充足、controller 持续消费；watcher 已
// 注销时经 done 立即放弃）。
func (f *FakeSecretStore) orderedDeliverLocked(ws []*fakeWatcher, ev Event) {
	f.deliverMu.Lock()
	defer f.deliverMu.Unlock()
	f.mu.Unlock()
	for _, w := range ws {
		select {
		case w.ch <- ev:
		case <-w.done:
		}
	}
}

func copyBytes(m map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = append([]byte(nil), v...)
	}
	return out
}
