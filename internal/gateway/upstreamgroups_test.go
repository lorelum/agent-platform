package gateway

import (
	"context"
	"errors"
	"testing"
)

// 预置组 CRUD（#156）：三件事共同的纪律——不触碰生效槽（generation 不变）、
// 不覆盖 Secret 其它键、凭据不回显。取值校验复用 /admin/config 的同一矩阵。

// secretFields / secretRV 在锁内取一份快照（-race 下也干净）。
func secretFields(t *testing.T, fake *FakeSecretStore) map[string][]byte {
	t.Helper()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	out := make(map[string][]byte, len(fake.fields))
	for k, v := range fake.fields {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

func secretRV(t *testing.T, fake *FakeSecretStore) string {
	t.Helper()
	_, rv, err := fake.Get(context.Background())
	if err != nil {
		t.Fatalf("读 Secret rv: %v", err)
	}
	return rv
}

func groupFieldsWith(fake *FakeSecretStore) map[string]string {
	fields := testFields()
	fields[PresetBaseURLKey("relay-a")] = "https://relay.example.com"
	fields[PresetAPIKeyKey("relay-a")] = "relay-key-a"
	fake.ExternalPatch(fields)
	return fields
}

func TestPutUpstreamGroupIsIdempotentAndKeepsGeneration(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	before := store.Load().Generation

	view, err := store.PutUpstreamGroup(context.Background(), "relay-b", "https://relay.example.com", "relay-key-b")
	if err != nil {
		t.Fatalf("PutUpstreamGroup: %v", err)
	}
	if view.Alias != "relay-b" || view.BaseURL != "https://relay.example.com" || view.KeyFingerprint != KeyFingerprint("relay-key-b") {
		t.Fatalf("view = %+v", view)
	}
	if got := string(secretFields(t, fake)[PresetAPIKeyKey("relay-b")]); got != "relay-key-b" {
		t.Fatalf("Secret 未写入该组: %q", got)
	}
	// 组操作不碰生效槽：generation 与快照取值都不变
	if after := store.Load(); after.Generation != before || after.UpstreamAPIKey != "test-upstream-key-1" {
		t.Fatalf("生效槽被扰动: before=%d after=%+v", before, after.Generation)
	}

	rvBefore := secretRV(t, fake)
	if _, err := store.PutUpstreamGroup(context.Background(), "relay-b", "https://relay.example.com", "relay-key-b"); err != nil {
		t.Fatalf("同值重复提交: %v", err)
	}
	if rvAfter := secretRV(t, fake); rvAfter != rvBefore {
		t.Fatalf("同值重复提交不应写 Secret（rv %s -> %s）", rvBefore, rvAfter)
	}
}

func TestPutUpstreamGroupRejectsDuplicatePair(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	groupFieldsWith(fake)

	_, err := store.PutUpstreamGroup(context.Background(), "relay-c", "https://relay.example.com", "relay-key-a")
	if !errors.Is(err, ErrUpstreamGroupConflict) {
		t.Fatalf("同值两组应 409 语义，got %v", err)
	}
	if got := string(secretFields(t, fake)[PresetAPIKeyKey("relay-c")]); got != "" {
		t.Fatalf("冲突时不应写入: %q", got)
	}
	// 同 baseURL、不同 key 是合法形态（中转站按 key 区分套餐）
	if _, err := store.PutUpstreamGroup(context.Background(), "relay-c", "https://relay.example.com", "relay-key-c"); err != nil {
		t.Fatalf("同站点不同 key 应可建组: %v", err)
	}
}

func TestPutUpstreamGroupValidatesValues(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)

	for name, tc := range map[string]struct{ alias, baseURL, apiKey string }{
		"别名形状非法":           {"Relay", "https://relay.example.com", "k"},
		"baseURL 非 origin": {"ok-alias", "ftp://relay.example.com", "k"},
		"key 含空白":          {"ok-alias", "https://relay.example.com", " k "},
		"key 为空":           {"ok-alias", "https://relay.example.com", ""},
	} {
		if _, err := store.PutUpstreamGroup(context.Background(), tc.alias, tc.baseURL, tc.apiKey); !errors.Is(err, ErrUpstreamConfigInvalid) {
			t.Fatalf("%s: 期望 ErrUpstreamConfigInvalid, got %v", name, err)
		}
	}
}

func TestDeleteUpstreamGroupIsIdempotent(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	groupFieldsWith(fake)

	existed, err := store.DeleteUpstreamGroup(context.Background(), "relay-a")
	if err != nil || !existed {
		t.Fatalf("删除已存在组: existed=%v err=%v", existed, err)
	}
	if _, ok := secretFields(t, fake)[PresetBaseURLKey("relay-a")]; ok {
		t.Fatal("baseURL 键未删除")
	}
	if _, ok := secretFields(t, fake)[PresetAPIKeyKey("relay-a")]; ok {
		t.Fatal("api-key 键未删除")
	}
	if got := store.Load().Generation; got == 0 {
		t.Fatal("生效槽快照不应被清空")
	}
	rvBefore := secretRV(t, fake)
	existed, err = store.DeleteUpstreamGroup(context.Background(), "relay-a")
	if err != nil || existed {
		t.Fatalf("重复删除应幂等: existed=%v err=%v", existed, err)
	}
	if rvAfter := secretRV(t, fake); rvAfter != rvBefore {
		t.Fatalf("重复删除不应写 Secret（rv %s -> %s）", rvBefore, rvAfter)
	}
}

func TestRenameUpstreamGroupMovesKeysOnce(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	groupFieldsWith(fake)
	generation := store.Load().Generation

	view, err := store.RenameUpstreamGroup(context.Background(), "relay-a", "relay-pro")
	if err != nil {
		t.Fatalf("RenameUpstreamGroup: %v", err)
	}
	if view.Alias != "relay-pro" || view.KeyFingerprint != KeyFingerprint("relay-key-a") {
		t.Fatalf("view = %+v", view)
	}
	fields := secretFields(t, fake)
	if _, ok := fields[PresetBaseURLKey("relay-a")]; ok {
		t.Fatal("旧 baseURL 键仍在")
	}
	if _, ok := fields[PresetAPIKeyKey("relay-a")]; ok {
		t.Fatal("旧 api-key 键仍在")
	}
	if string(fields[PresetAPIKeyKey("relay-pro")]) != "relay-key-a" {
		t.Fatalf("改名不应改值: %q", string(fields[PresetAPIKeyKey("relay-pro")]))
	}
	if got := store.Load().Generation; got != generation {
		t.Fatalf("改名不应触碰生效槽: generation %d -> %d", generation, got)
	}

	if _, err := store.PutUpstreamGroup(context.Background(), "relay-b", "https://relay.example.com", "relay-key-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RenameUpstreamGroup(context.Background(), "relay-pro", "relay-b"); !errors.Is(err, ErrUpstreamGroupConflict) {
		t.Fatalf("目标名已存在应冲突, got %v", err)
	}
	if _, err := store.RenameUpstreamGroup(context.Background(), "nope", "whatever"); !errors.Is(err, ErrUpstreamAliasNotFound) {
		t.Fatalf("源组未定义应 404 语义, got %v", err)
	}
	if _, err := store.RenameUpstreamGroup(context.Background(), "relay-pro", "relay-pro"); !errors.Is(err, ErrUpstreamConfigInvalid) {
		t.Fatalf("同名改名应 400 语义, got %v", err)
	}
}

func TestUpstreamGroupLifecycleKeepsActiveSlotIntact(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	groupFieldsWith(fake)
	before := store.Load()

	if _, err := store.PutUpstreamGroup(context.Background(), "relay-new", "https://relay.example.com", "relay-key-new"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RenameUpstreamGroup(context.Background(), "relay-new", "relay-newer"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteUpstreamGroup(context.Background(), "relay-newer"); err != nil {
		t.Fatal(err)
	}
	after := store.Load()
	if after.Generation != before.Generation || after.UpstreamAPIKey != before.UpstreamAPIKey ||
		after.UpstreamOrigin.String() != before.UpstreamOrigin.String() {
		t.Fatalf("生效槽被扰动: before=%+v after generation=%d key=%q origin=%s",
			before.Generation, after.Generation, after.UpstreamAPIKey, after.UpstreamOrigin)
	}
}
