package gateway

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestPersistFirstBlocksPublicationUntilWriteConfirmed(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.OnPatchEnter = make(chan struct{}, 1)
	fake.BlockPatch = make(chan struct{})
	s := startTestStore(t, fake)
	done := make(chan error, 1)
	go func() {
		_, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("new-confirmed-key"))
		done <- err
	}()
	select {
	case <-fake.OnPatchEnter:
	case <-time.After(time.Second):
		t.Fatal("patch did not start")
	}
	old := s.Load().Responses.APIKey
	returned := false
	select {
	case <-done:
		returned = true
	default:
	}
	close(fake.BlockPatch)
	if !returned {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if old != "test-upstream-key-1" || returned {
		t.Fatalf("unconfirmed candidate was published or acknowledged: key=%q returned=%v", old, returned)
	}
}

// loadedSlotKey 返回当前发布快照中协议槽的 key（未配置为空串）。
func loadedSlotKey(s *Store, p Protocol) string {
	slot, _ := s.Load().slot(p)
	return slot.APIKey
}

func TestPersistFirstWriteFailureNeverPublishesCandidate(t *testing.T) {
	for _, p := range protocols {
		t.Run(string(p), func(t *testing.T) {
			fake := NewFakeSecretStore(testFields())
			fake.FailNextPatch(errors.New("transport outcome unavailable"))
			s := startTestStore(t, fake)
			before := loadedSlotKey(s, p)
			_, err := s.ApplyConfirmed(context.Background(), p, ptr("http://upstream.infra-prod.svc:3000"), ptr("new-unconfirmed-key"))
			if err == nil {
				t.Fatal("unconfirmed write must not return success")
			}
			if got := loadedSlotKey(s, p); got != before || s.Load().Generation != 1 {
				t.Fatalf("unconfirmed candidate published: %q", got)
			}
		})
	}
}

type confirmationFaultSource struct {
	*FakeSecretStore
	afterPatch       func(SecretData, string) (SecretData, string, error)
	failVerification atomic.Bool
}

func (f *confirmationFaultSource) Patch(ctx context.Context, set map[string][]byte, remove []string, rv string) (SecretData, string, error) {
	data, version, err := f.FakeSecretStore.Patch(ctx, set, remove, rv)
	if err == nil && f.afterPatch != nil {
		return f.afterPatch(data, version)
	}
	return data, version, err
}
func (f *confirmationFaultSource) Get(ctx context.Context) (SecretData, string, error) {
	if f.failVerification.Load() {
		return SecretData{}, "", errors.New("verification unavailable")
	}
	return f.FakeSecretStore.Get(ctx)
}
func startConfirmationStore(t *testing.T, src SecretStore) *Store {
	t.Helper()
	s, err := StartStore(context.Background(), src, StoreOptions{Matrix: UpstreamMatrixPolicy{Permissive: true}, PatchTimeout: 100 * time.Millisecond, BackoffBase: time.Millisecond, BackoffMax: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestPersistFirstLostConfirmationHasNoWriteRetry(t *testing.T) {
	for _, p := range protocols {
		_, keyKey := p.slotKeys()
		for _, mode := range []string{"target", "overwritten", "unreachable"} {
			t.Run(string(p)+"/"+mode, func(t *testing.T) {
				src := &confirmationFaultSource{FakeSecretStore: NewFakeSecretStore(testFields())}
				var writes atomic.Int32
				src.afterPatch = func(data SecretData, rv string) (SecretData, string, error) {
					writes.Add(1)
					if mode == "overwritten" {
						src.ExternalPatch(map[string]string{keyKey: "external-later-key"})
					}
					if mode == "unreachable" {
						src.failVerification.Store(true)
					}
					return SecretData{}, "", errors.New("patch reply lost")
				}
				s := startConfirmationStore(t, src)
				result, err := s.ApplyConfirmed(context.Background(), p, ptr("http://upstream.infra-prod.svc:3000"), ptr("target-persisted-key"))
				if mode == "target" {
					if err != nil || result.Snapshot.ResourceVersion != "2" || result.Snapshot.Generation != 2 || loadedSlotKey(s, p) != "target-persisted-key" {
						t.Fatalf("target confirmation: result=%+v err=%v", result.Persistence, err)
					}
				} else if !errors.Is(err, ErrConfigWriteUnknown) {
					t.Fatalf("expected unknown, got %v", err)
				}
				if mode == "overwritten" {
					eventually(t, "real subsequent writer preserved", func() bool { return loadedSlotKey(s, p) == "external-later-key" })
				}
				src.failVerification.Store(false)
				time.Sleep(20 * time.Millisecond)
				if writes.Load() != 1 {
					t.Fatal("unknown outcome started background write retry")
				}
				data, _, getErr := src.FakeSecretStore.Get(context.Background())
				if getErr != nil || (mode != "overwritten" && string(data.Fields[keyKey]) != "target-persisted-key") {
					t.Fatal("test did not commit the target")
				}
			})
		}
	}
}

func TestPersistFirstEqualMemoryRequiresDurableSource(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)
	fake.ExternalDelete()
	eventually(t, "source deletion diagnosed", func() bool { return s.Persist().Status == PersistFailed })
	if _, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, nil); !errors.Is(err, ErrConfigWriteRejected) {
		t.Fatalf("same memory with missing Secret must not succeed: %v", err)
	}
	if s.Load().Generation != 1 {
		t.Fatal("same-value failure advanced generation")
	}
	fake.ExternalRestore(testFields())
	eventually(t, "deleted source recreated", func() bool { return s.Persist().Status == PersistSynced })
	result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, nil)
	if err != nil || result.Changed || result.Snapshot.Generation != 1 || result.Snapshot.ResourceVersion != "3" {
		t.Fatalf("same-value confirmed result=%+v err=%v", result.Persistence, err)
	}
}

func TestPersistFirstCompletePatchSnapshotCarriesTokenAndRejectsInvalidSource(t *testing.T) {
	for _, token := range []string{"rotated-admin-token", ""} {
		t.Run(token, func(t *testing.T) {
			fake := NewFakeSecretStore(testFields())
			s := startTestStore(t, fake)
			fake.MutateBeforePatch(map[string]string{SecretKeyAdminToken: token})
			result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("target-key"))
			if token == "" {
				if !errors.Is(err, ErrConfigPublishFailed) || s.Load().Generation != 1 {
					t.Fatalf("invalid persisted source published: %v", err)
				}
			} else if err != nil || s.AdminToken() != token || result.Snapshot.ResourceVersion != "3" {
				t.Fatalf("patch response token/version lost: %v", err)
			}
		})
	}
}

type lateWatchSource struct {
	*FakeSecretStore
	entered chan struct{}
	calls   atomic.Int32
}

func (f *lateWatchSource) Watch(ctx context.Context, rv string, events chan<- Event) error {
	if f.calls.Add(1) == 1 {
		close(f.entered)
		<-ctx.Done()
		// Deliberately send even after cancellation: cancellation alone is not fencing.
		events <- Event{Type: EventModified, RV: "old-observer-version", Data: SecretData{Fields: fieldsToBytes(testFields())}}
		events <- Event{Type: EventError, Reason: "late old observer error"}
		return ctx.Err()
	}
	return f.FakeSecretStore.Watch(ctx, rv, events)
}
func TestPersistFirstLateOldWatchCannotUndoConfirmation(t *testing.T) {
	src := &lateWatchSource{FakeSecretStore: NewFakeSecretStore(testFields()), entered: make(chan struct{})}
	s := startConfirmationStore(t, src)
	<-src.entered
	result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("confirmed-new-key"))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "new observation registered", func() bool { return src.WatcherCount() > 0 })
	src.ExternalPatch(map[string]string{PresetBaseURLKey("x"): "https://preset.example"})
	eventually(t, "new stream event handled", func() bool { return s.Persist().ResourceVersion == "3" })
	if s.Load().Responses.APIKey != "confirmed-new-key" || s.Load().Generation != result.Snapshot.Generation || s.Persist().Status != PersistSynced {
		t.Fatal("old observer crossed publication barrier")
	}
	src.ExternalPatch(map[string]string{SecretKeyUpstreamAPIKey: "real-later-key"})
	eventually(t, "real later update retained", func() bool { return s.Load().Responses.APIKey == "real-later-key" })
}

type lateRelistSource struct {
	*FakeSecretStore
	entered chan struct{}
	gets    atomic.Int32
	watches atomic.Int32
}

func (f *lateRelistSource) Watch(ctx context.Context, rv string, events chan<- Event) error {
	if f.watches.Add(1) == 1 {
		return ErrWatchGone
	}
	return f.FakeSecretStore.Watch(ctx, rv, events)
}
func (f *lateRelistSource) Get(ctx context.Context) (SecretData, string, error) {
	if f.gets.Add(1) == 2 {
		data, rv, err := f.FakeSecretStore.Get(ctx)
		close(f.entered)
		<-ctx.Done()
		// The already captured GET result arrives after cancellation.
		return data, rv, err
	}
	return f.FakeSecretStore.Get(ctx)
}
func TestPersistFirstLateRelistCannotUndoConfirmation(t *testing.T) {
	src := &lateRelistSource{FakeSecretStore: NewFakeSecretStore(testFields()), entered: make(chan struct{})}
	s := startConfirmationStore(t, src)
	<-src.entered
	result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("confirmed-new-key"))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "new observation registered", func() bool { return src.WatcherCount() > 0 })
	src.ExternalPatch(map[string]string{PresetAPIKeyKey("x"): "preset-key"})
	eventually(t, "new observation processed", func() bool { return s.Persist().ResourceVersion == "3" })
	if s.Load().Generation != result.Snapshot.Generation || s.Load().Responses.APIKey != "confirmed-new-key" {
		t.Fatal("late relist replaced newer confirmation")
	}
}

// 三个槽共用 generation：任一槽写入都推进它，响应绑定本次操作的槽与确认版本。
func TestPersistFirstResponseBoundToOwnResult(t *testing.T) {
	for i, pa := range protocols {
		pb := protocols[(i+1)%len(protocols)]
		t.Run(string(pa)+"-then-"+string(pb), func(t *testing.T) {
			s := startTestStore(t, NewFakeSecretStore(testFields()))
			base := ptr("http://upstream.infra-prod.svc:3000")
			a, err := s.ApplyConfirmed(context.Background(), pa, base, ptr("request-a-key"))
			if err != nil {
				t.Fatal(err)
			}
			b, err := s.ApplyConfirmed(context.Background(), pb, base, ptr("request-b-key"))
			if err != nil {
				t.Fatal(err)
			}
			viewA := configViewFor(a.Snapshot, pa, a.Persistence)
			viewB := configViewFor(b.Snapshot, pb, b.Persistence)
			if viewA.Generation != 2 || viewA.Confirmation.ResourceVersion != "2" || *viewA.ApiKey.Fingerprint != KeyFingerprint("request-a-key") ||
				viewB.Generation != 3 || viewB.Confirmation.ResourceVersion != "3" || *viewB.ApiKey.Fingerprint != KeyFingerprint("request-b-key") {
				t.Fatal("completion response used a later operation's state")
			}
		})
	}
}

func TestPersistFirstCancellationAndShutdownDoNotDeadlock(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.OnPatchEnter = make(chan struct{}, 1)
	fake.BlockPatch = make(chan struct{})
	s := startTestStore(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := s.ApplyConfirmed(ctx, ProtocolResponses, nil, ptr("canceled-key")); done <- err }()
	<-fake.OnPatchEnter
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrConfigWriteUnknown) {
			t.Fatalf("canceled submitted operation must remain unknown: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled apply blocked")
	}
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("shutdown deadlocked")
	}
	if s.Load().Generation != 1 {
		t.Fatal("canceled blocked write published")
	}
}

func TestPersistFirstQueuedTimeoutIsNotUnknownOrLateWrite(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	fake.OnPatchEnter = make(chan struct{}, 1)
	fake.BlockPatch = make(chan struct{})
	s := startTestStore(t, fake)
	a := make(chan error, 1)
	go func() {
		_, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("request-a-key"))
		a <- err
	}()
	<-fake.OnPatchEnter
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := s.ApplyConfirmed(ctx, ProtocolResponses, nil, ptr("request-b-expired-key"))
	close(fake.BlockPatch)
	if !errors.Is(err, ErrConfigApplyTimeout) {
		t.Fatalf("not-started request mislabeled: %v", err)
	}
	if err := <-a; err != nil {
		t.Fatal(err)
	}
	// A subsequent confirmed no-op has passed the expired request in the FIFO.
	result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, nil)
	if err != nil || result.Snapshot.ResourceVersion != "2" || result.Snapshot.Responses.APIKey != "request-a-key" {
		t.Fatalf("expired queued request wrote late: %v", err)
	}
}

func TestPersistFirstLaterCommitBeforeObserverRestartStillWins(t *testing.T) {
	src := &confirmationFaultSource{FakeSecretStore: NewFakeSecretStore(testFields())}
	src.afterPatch = func(data SecretData, rv string) (SecretData, string, error) {
		src.ExternalPatch(map[string]string{SecretKeyUpstreamAPIKey: "later-committed-key"})
		return data, rv, nil
	}
	s := startConfirmationStore(t, src)
	result, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, ptr("this-operation-key"))
	if err != nil || result.Snapshot.ResourceVersion != "2" || result.Snapshot.Generation != 2 || result.Snapshot.Responses.APIKey != "this-operation-key" {
		t.Fatalf("own confirmation changed: %v", err)
	}
	eventually(t, "update committed while watch paused is replayed", func() bool { return s.Load().Responses.APIKey == "later-committed-key" && s.Load().Generation == 3 })
}

type missingConfirmationVersionSource struct {
	*FakeSecretStore
	reads atomic.Int32
}

func (f *missingConfirmationVersionSource) Get(ctx context.Context) (SecretData, string, error) {
	data, rv, err := f.FakeSecretStore.Get(ctx)
	if f.reads.Add(1) > 1 {
		rv = ""
	}
	return data, rv, err
}
func TestPersistFirstSameValueMissingSourceVersionIsUnknown(t *testing.T) {
	src := &missingConfirmationVersionSource{FakeSecretStore: NewFakeSecretStore(testFields())}
	s := startConfirmationStore(t, src)
	if _, err := s.ApplyConfirmed(context.Background(), ProtocolResponses, nil, nil); !errors.Is(err, ErrConfigWriteUnknown) {
		t.Fatalf("invalid confirmation version accepted: %v", err)
	}
	if s.Load().Generation != 1 {
		t.Fatal("invalid confirmation advanced generation")
	}
	_, rv, _ := src.FakeSecretStore.Get(context.Background())
	if rv != "1" {
		t.Fatal("unconfirmable same value triggered a write")
	}
}
