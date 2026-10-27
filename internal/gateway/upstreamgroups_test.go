package gateway

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"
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

func TestCreateUpstreamGroupDoesNotReplaceExisting(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	groupFieldsWith(fake)
	_, err := store.CreateUpstreamGroup(context.Background(), "relay-a", "https://other.example.com", "replacement-key")
	if !errors.Is(err, ErrUpstreamGroupConflict) {
		t.Fatalf("create existing alias must conflict: %v", err)
	}
	fields := secretFields(t, fake)
	if string(fields[PresetBaseURLKey("relay-a")]) != "https://relay.example.com" ||
		string(fields[PresetAPIKeyKey("relay-a")]) != "relay-key-a" {
		t.Fatal("create replaced the existing group")
	}
}

func TestUpstreamGroupUpdateIsIdempotentAndKeepsGeneration(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	before := store.Load().Generation

	view, err := store.CreateUpstreamGroup(context.Background(), "relay-b", "https://relay.example.com", "relay-key-b")
	if err != nil {
		t.Fatalf("CreateUpstreamGroup: %v", err)
	}
	if view.Alias != "relay-b" || view.BaseURL != "https://relay.example.com" || view.KeyFingerprint != KeyFingerprint("relay-key-b") {
		t.Fatalf("view = %+v", view)
	}
	if got := string(secretFields(t, fake)[PresetAPIKeyKey("relay-b")]); got != "relay-key-b" {
		t.Fatalf("Secret 未写入该组: %q", got)
	}
	// 组操作不碰生效槽：generation 与快照取值都不变
	if after := store.Load(); after.Generation != before || after.Responses.APIKey != "test-upstream-key-1" {
		t.Fatalf("生效槽被扰动: before=%d after=%+v", before, after.Generation)
	}

	rvBefore := secretRV(t, fake)
	if _, err := store.UpdateUpstreamGroup(context.Background(), "relay-b", nil, nil); err != nil {
		t.Fatalf("同值重复提交: %v", err)
	}
	if rvAfter := secretRV(t, fake); rvAfter != rvBefore {
		t.Fatalf("同值重复提交不应写 Secret（rv %s -> %s）", rvBefore, rvAfter)
	}
}

func TestCreateUpstreamGroupEnforcesClusterServiceCIDR(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store, err := StartStore(context.Background(), fake, StoreOptions{
		Matrix:       UpstreamMatrixPolicy{ClusterServiceCIDRs: []netip.Prefix{netip.MustParsePrefix("10.43.0.0/16")}},
		BackoffBase:  time.Millisecond,
		BackoffMax:   5 * time.Millisecond,
		PatchTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("StartStore: %v", err)
	}
	t.Cleanup(store.Close)

	view, err := store.CreateUpstreamGroup(context.Background(), "relay-ip", "http://10.43.229.28:3000", "relay-key-ip")
	if err != nil || view.BaseURL != "http://10.43.229.28:3000" {
		t.Fatalf("ClusterIP :3000 = %+v, %v", view, err)
	}
	if _, err := store.CreateUpstreamGroup(context.Background(), "relay-bad", "http://10.44.1.2:3000", "relay-key-bad"); !errors.Is(err, ErrUpstreamConfigInvalid) {
		t.Fatalf("Service CIDR 外 literal 应拒绝, got %v", err)
	}
}

func TestCreateUpstreamGroupValidatesValues(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)

	for name, tc := range map[string]struct{ alias, baseURL, apiKey string }{
		"别名形状非法":           {"Relay", "https://relay.example.com", "k"},
		"baseURL 非 origin": {"ok-alias", "ftp://relay.example.com", "k"},
		"key 含空白":          {"ok-alias", "https://relay.example.com", " k "},
		"key 为空":           {"ok-alias", "https://relay.example.com", ""},
	} {
		if _, err := store.CreateUpstreamGroup(context.Background(), tc.alias, tc.baseURL, tc.apiKey); !errors.Is(err, ErrUpstreamConfigInvalid) {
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

	if _, err := store.CreateUpstreamGroup(context.Background(), "relay-b", "https://relay.example.com", "relay-key-b"); err != nil {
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
func TestRenameUpstreamGroupPreservesValuesAndNormalizesResponse(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
		listed          bool
	}{
		{"合法历史地址", "http://RELAY.NS.SVC.:3000", "http://relay.ns.svc:3000", true},
		{"非法历史地址仍可改名", "http://relay-service:3000", "http://relay-service:3000", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := testFields()
			fields[PresetBaseURLKey("old")] = tc.raw
			fields[PresetAPIKeyKey("old")] = "rename-key"
			fake := NewFakeSecretStore(fields)
			store, err := StartStore(context.Background(), fake, StoreOptions{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(store.Close)
			srv := newAdminServerForStore(t, store)
			code, body := adminDo(t, srv, "POST", "/admin/upstreams/old/rename", `{"newAlias":"renamed"}`, true)
			if code != 200 || body["baseURL"] != tc.want {
				t.Fatalf("rename: %d %v", code, body)
			}
			persisted := secretFields(t, fake)
			if string(persisted[PresetBaseURLKey("renamed")]) != tc.raw ||
				string(persisted[PresetAPIKeyKey("renamed")]) != "rename-key" {
				t.Fatal("改名必须原样搬迁 URL 和 key")
			}
			code, body = adminDo(t, srv, "GET", "/admin/upstreams", "", true)
			if code != 200 {
				t.Fatalf("list: %d %v", code, body)
			}
			groups, ok := body["groups"].([]any)
			if !ok {
				t.Fatalf("invalid groups: %v", body)
			}
			found := false
			for _, item := range groups {
				group, ok := item.(map[string]any)
				if ok && group["alias"] == "renamed" {
					found = true
					if group["baseURL"] != tc.want {
						t.Fatalf("rename/list 不一致: %v", group)
					}
				}
			}
			if found != tc.listed {
				t.Fatalf("listed=%v, want %v", found, tc.listed)
			}
		})
	}
}

func TestUpstreamGroupLifecycleKeepsActiveSlotIntact(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	groupFieldsWith(fake)
	before := store.Load()

	if _, err := store.CreateUpstreamGroup(context.Background(), "relay-new", "https://relay.example.com", "relay-key-new"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RenameUpstreamGroup(context.Background(), "relay-new", "relay-newer"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteUpstreamGroup(context.Background(), "relay-newer"); err != nil {
		t.Fatal(err)
	}
	after := store.Load()
	if after.Generation != before.Generation || after.Responses.APIKey != before.Responses.APIKey ||
		after.Responses.Origin.String() != before.Responses.Origin.String() {
		t.Fatalf("生效槽被扰动: before=%+v after generation=%d key=%q origin=%s",
			before.Generation, after.Generation, after.Responses.APIKey, after.Responses.Origin)
	}
}

// ---- #186 并发契约：读-判-写窗口内的外部写不得穿透守卫 ----
// 手法：MutateBeforePatch 在「读取通过检查之后、PATCH 落盘之前」注入一次外部
// 写（rv 递增）——前置条件失效 → rvWrite 重读重判 → 守卫在最新字段上重新裁决。

func TestCreateUpstreamGroupAliasTakenConcurrently(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)
	fake.MutateBeforePatch(map[string]string{
		PresetBaseURLKey("relay-b"): "https://other.example.com",
		PresetAPIKeyKey("relay-b"):  "other-key",
	})
	_, err := s.CreateUpstreamGroup(context.Background(), "relay-b", "https://relay.example.com", "relay-key-a")
	if !errors.Is(err, ErrUpstreamGroupConflict) {
		t.Fatalf("concurrent create must conflict: %v", err)
	}
	if string(secretFields(t, fake)[PresetAPIKeyKey("relay-b")]) != "other-key" {
		t.Fatal("concurrent create was overwritten")
	}
}

// 窗口内目标别名被占用：rename 在重读重判后拒绝，源组保持原状。
func TestRenameUpstreamGroupTargetTakenConcurrently(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)
	groupFieldsWith(fake)
	fake.MutateBeforePatch(map[string]string{
		PresetBaseURLKey("relay-b"): "https://other.example.com",
		PresetAPIKeyKey("relay-b"):  "other-key",
	})

	_, err := s.RenameUpstreamGroup(context.Background(), "relay-a", "relay-b")
	if !errors.Is(err, ErrUpstreamGroupConflict) {
		t.Fatalf("窗口内目标被占用应 409: %v", err)
	}
	fields := secretFields(t, fake)
	if _, ok := fields[PresetBaseURLKey("relay-a")]; !ok {
		t.Fatal("被拒绝的 rename 不得动源组（relay-a 应保持）")
	}
	if string(fields[PresetBaseURLKey("relay-b")]) != "https://other.example.com" {
		t.Fatal("外部写入的 relay-b 应保持原值（非本方搬迁值）")
	}
}

// 窗口内源组值被并发更新：重读重判后搬迁的是**最新值**，不是过期读取值。
func TestRenameUpstreamGroupSourceMutatedConcurrently(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)
	groupFieldsWith(fake)
	fake.MutateBeforePatch(map[string]string{
		PresetAPIKeyKey("relay-a"): "relay-key-new", // 源值在窗口内被外部更新
	})

	view, err := s.RenameUpstreamGroup(context.Background(), "relay-a", "relay-b")
	if err != nil {
		t.Fatalf("源值被并发更新后 rename 应以最新值成功: %v", err)
	}
	if view.KeyFingerprint != KeyFingerprint("relay-key-new") {
		t.Fatalf("视图指纹应为最新值: %s", view.KeyFingerprint)
	}
	fields := secretFields(t, fake)
	if string(fields[PresetAPIKeyKey("relay-b")]) != "relay-key-new" {
		t.Fatalf("搬迁值应为窗口内更新后的最新值: %s", fields[PresetAPIKeyKey("relay-b")])
	}
	if _, ok := fields[PresetAPIKeyKey("relay-a")]; ok {
		t.Fatal("源键应已删除（同一次 PATCH 原子搬迁）")
	}
}

// 冲突耗尽：重读重判后仍冲突（外部写密集）→ 409 交回 UI，不无限竞争。
func TestRvWriteConflictExhaustionSurfaces409(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	s := startTestStore(t, fake)

	err := s.rvWrite(context.Background(), func(fields map[string][]byte, rv string) error {
		return ErrSecretConflict // 模拟每一轮 PATCH 都撞前置条件
	})
	if !errors.Is(err, ErrUpstreamGroupConflict) {
		t.Fatalf("冲突耗尽应映射为 ErrUpstreamGroupConflict（409）: %v", err)
	}
}

func TestUpdateUpstreamGroupPreservesOmittedFields(t *testing.T) {
	for _, tc := range []struct {
		name, alias       string
		base, key         *string
		wantBase, wantKey string
		wantErr           error
	}{
		{"address only", "relay-a", ptr("https://other.example.com"), nil, "https://other.example.com", "relay-key-a", nil},
		{"key only", "relay-a", nil, ptr("replacement-key"), "https://relay.example.com", "replacement-key", nil},
		{"empty key", "relay-a", nil, ptr(""), "https://relay.example.com", "relay-key-a", ErrUpstreamConfigInvalid},
		{"empty address", "relay-a", ptr(""), nil, "https://relay.example.com", "relay-key-a", ErrUpstreamConfigInvalid},
		{"missing group", "missing", ptr("https://other.example.com"), ptr("replacement-key"), "https://relay.example.com", "relay-key-a", ErrUpstreamAliasNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := NewFakeSecretStore(testFields())
			store := startTestStore(t, fake)
			groupFieldsWith(fake)
			_, err := store.UpdateUpstreamGroup(context.Background(), tc.alias, tc.base, tc.key)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("update error = %v, want %v", err, tc.wantErr)
			}
			fields := secretFields(t, fake)
			if string(fields[PresetBaseURLKey("relay-a")]) != tc.wantBase || string(fields[PresetAPIKeyKey("relay-a")]) != tc.wantKey {
				t.Fatal("update did not retain the expected address and credential")
			}
		})
	}
}

func TestUpdateUpstreamGroupRetainsConcurrentKeyRotation(t *testing.T) {
	fake := NewFakeSecretStore(testFields())
	store := startTestStore(t, fake)
	groupFieldsWith(fake)
	fake.MutateBeforePatch(map[string]string{PresetAPIKeyKey("relay-a"): "rotated-key"})
	_, err := store.UpdateUpstreamGroup(context.Background(), "relay-a", ptr("https://other.example.com"), nil)
	if err != nil {
		t.Fatal(err)
	}
	fields := secretFields(t, fake)
	if string(fields[PresetAPIKeyKey("relay-a")]) != "rotated-key" || string(fields[PresetBaseURLKey("relay-a")]) != "https://other.example.com" {
		t.Fatal("address update lost the concurrent key rotation")
	}
}
