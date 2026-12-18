package gateway

// FakeSecretStore 与其全部辅助（测试专用，原在生产文件 secretsource.go 内——
// 仅测试引用的代码归测试文件，行为零变化）。

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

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
	history  []Event

	deliverMu sync.Mutex // 事件投递串行化（获取顺序 = rv 顺序，见上）

	patchErr error // 一次性故障
	getErr   error // 一次性故障
	watchErr error // 一次性故障

	// watchErrSticky 非 nil 时每次 Watch 立即失败且不清除（快速失败循环），
	// 与一次性的 watchErr 相对——runWatch 退避增长语义测试用。
	watchErrSticky error
	// watchLifetime > 0 时，Watch 在该真实时长后自行断开（io.EOF，非 410
	// 常规断开形态），模拟 apiserver 40-60min 的常规 watch 轮换；
	// 0 = 阻塞至 ctx 取消（旧行为）。
	watchLifetime time.Duration

	// OnPatchEnter 非空时，每次 Patch 进入时发一个信号（非阻塞）——
	// 用于测试 persist-first 写调用保持等待，不提前返回。
	OnPatchEnter chan struct{}
	// BlockPatch 非空时，Patch 阻塞直到该 chan 关闭（测试用）。
	BlockPatch chan struct{}
	// DelayGet 非空时，Get 先等待该时长（或 ctx 取消）——BootTimeout 测试用。
	DelayGet time.Duration

	// mutateBeforePatch 非空时，下一次 Patch 在前置条件检查前先应用这组
	// 外部变更（rv 递增）——模拟「读-判之后、写之前」窗口内的并发外部写，
	// 制造前置条件失效（#186 竞态回归）。一次性。
	mutateBeforePatch map[string]string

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

// Patch implements SecretStore。
// preconditionRV 非空且与当前 rv 不一致 → ErrSecretConflict，本次写入不应用
// （#186：对齐真实 apiserver 的 merge-patch 前置条件语义）。mutateBeforePatch
// 钩子在前置条件检查前生效（模拟读-判-写窗口内的并发外部写）。
func (f *FakeSecretStore) Patch(ctx context.Context, set map[string][]byte, remove []string, preconditionRV string) (SecretData, string, error) {
	f.mu.Lock()
	if f.deleted {
		f.mu.Unlock()
		return SecretData{}, "", fmt.Errorf("%w: Secret missing", ErrSecretWriteRejected)
	}
	if f.patchErr != nil {
		err := f.patchErr
		f.patchErr = nil
		f.mu.Unlock()
		return SecretData{}, "", err
	}
	if f.mutateBeforePatch != nil {
		for k, v := range f.mutateBeforePatch {
			f.fields[k] = append([]byte(nil), v...)
		}
		f.mutateBeforePatch = nil
		f.rv++
	}
	if preconditionRV != "" && preconditionRV != strconv.Itoa(f.rv) {
		cur := strconv.Itoa(f.rv)
		f.mu.Unlock()
		return SecretData{}, "", fmt.Errorf("%w: 前置条件 rv=%s != 当前 rv=%s（窗口内并发写）", ErrSecretConflict, preconditionRV, cur)
	}
	if f.OnPatchEnter != nil {
		select {
		case f.OnPatchEnter <- struct{}{}:
		default:
		}
	}
	if f.BlockPatch != nil {
		select {
		case <-f.BlockPatch:
		case <-ctx.Done():
			f.mu.Unlock()
			return SecretData{}, "", ctx.Err()
		}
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
	ws := f.snapshotWatchersLocked()
	f.orderedDeliverLocked(ws, Event{Type: EventModified, RV: rv, Data: data})
	return data, rv, nil
}

// MutateBeforePatch 设定一次性注入：下一次 Patch 在前置条件检查前先应用这组
// 外部变更并递增 rv（#186 竞态回归——制造「读取之后、写入之前」的并发写）。
func (f *FakeSecretStore) MutateBeforePatch(fields map[string]string) {
	f.mu.Lock()
	f.mutateBeforePatch = fields
	f.mu.Unlock()
}

// Watch implements SecretStore：注册 watcher 后阻塞至 ctx 取消；
// watchLifetime > 0 时在存活该时长后自行断开（io.EOF）；watchErrSticky
// 立即失败（快速失败循环）——runWatch 退避语义测试注入点。
func (f *FakeSecretStore) Watch(ctx context.Context, sinceRV string, events chan<- Event) error {
	f.mu.Lock()
	f.watchCalls.Add(1)
	if f.watchErrSticky != nil {
		f.mu.Unlock()
		return f.watchErrSticky
	}
	if f.watchErr != nil {
		err := f.watchErr
		f.watchErr = nil
		f.mu.Unlock()
		return err
	}
	w := &fakeWatcher{ch: events, done: make(chan struct{})}
	f.watchers[w] = struct{}{}
	lifetime := f.watchLifetime
	history := append([]Event(nil), f.history...)
	deleted := f.deleted
	curRV := strconv.Itoa(f.rv)
	curFields := copyBytes(f.fields)
	f.deliverMu.Lock()
	f.mu.Unlock()
	if sinceRV == "" {
		if !deleted {
			select {
			case events <- Event{Type: EventAdded, RV: curRV, Data: SecretData{Fields: curFields}}:
			case <-ctx.Done():
			}
		}
	} else {
		since, _ := strconv.Atoi(sinceRV)
		for _, ev := range history {
			version, _ := strconv.Atoi(ev.RV)
			if version > since {
				select {
				case events <- ev:
				case <-ctx.Done():
				}
			}
		}
	}
	f.deliverMu.Unlock()

	if lifetime > 0 {
		timer := time.NewTimer(lifetime)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			f.unregisterWatcher(w)
			return io.EOF
		}
	} else {
		<-ctx.Done()
	}
	f.unregisterWatcher(w)
	return ctx.Err()
}

func (f *FakeSecretStore) unregisterWatcher(w *fakeWatcher) {
	f.mu.Lock()
	delete(f.watchers, w)
	f.mu.Unlock()
	close(w.done)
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

// SetStickyWatchErr 设定持续 Watch 故障（nil 清除）；SetWatchLifetime 设定
// Watch 自行断开时长（0 = 阻塞至 ctx 取消）。
func (f *FakeSecretStore) SetStickyWatchErr(err error) {
	f.mu.Lock()
	f.watchErrSticky = err
	f.mu.Unlock()
}
func (f *FakeSecretStore) SetWatchLifetime(d time.Duration) {
	f.mu.Lock()
	f.watchLifetime = d
	f.mu.Unlock()
}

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
	if ev.Type == EventModified || ev.Type == EventDeleted {
		f.history = append(f.history, ev)
	}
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
