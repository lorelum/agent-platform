package gateway

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestValidateUpstreamOrigin(t *testing.T) {
	cases := []struct {
		name            string
		in              string
		wantErrContains string
		wantNormalized  string
	}{
		{"http 带端口", "http://10.0.0.1:3000", "", "http://10.0.0.1:3000"},
		{"https 域名", "https://api.example.com", "", "https://api.example.com"},
		{"https 显式 443 规范化为裸 host", "https://api.example.com:443", "", "https://api.example.com"},
		{"https 裸尾斜杠", "https://api.example.com/", "", "https://api.example.com"},
		{"裸尾斜杠视作 origin", "http://h:3000/", "", "http://h:3000"},
		{"非法 scheme", "ftp://h", "scheme", ""},
		{"host 为空", "http://", "host", ""},
		{"userinfo", "http://u:p@h:3000", "userinfo", ""},
		{"带 path", "http://h:3000/v1", "path", ""},
		{"带 query", "http://h:3000?q=1", "query", ""},
		{"带 fragment", "http://h:3000#f", "fragment", ""},
		{"空串", "", "scheme", ""},
		// 端口矩阵（ADR 0004，生产策略 = ValidateUpstreamOrigin 默认）：
		// http 仅显式 :3000；https 仅默认/显式 443
		{"http 无端口（默认 80）拒绝", "http://h", "3000", ""},
		{"http :80 拒绝", "http://h:80", "3000", ""},
		{"http :8443 拒绝", "http://h:8443", "3000", ""},
		{"https :8443 拒绝", "https://h:8443", "443", ""},
		{"https :3000 拒绝", "https://h:3000", "443", ""},
	}
	for _, tc := range cases {
		u, err := ValidateUpstreamOrigin(tc.in)
		if tc.wantErrContains == "" {
			if err != nil {
				t.Errorf("%s: 意外报错: %v", tc.name, err)
				continue
			}
			if got := u.String(); got != tc.wantNormalized {
				t.Errorf("%s: 规范化结果 %q, 期望 %q", tc.name, got, tc.wantNormalized)
			}
		} else if err == nil || !strings.Contains(err.Error(), tc.wantErrContains) {
			t.Errorf("%s: 期望错误含 %q, got %v", tc.name, tc.wantErrContains, err)
		}
	}
}

// TestValidateUpstreamOriginPermissive：AllowAnyPort 仅逃逸端口矩阵（httptest
// 随机端口上游），origin-only 其余检查（scheme/userinfo/path/query）仍然全部生效。
func TestValidateUpstreamOriginPermissive(t *testing.T) {
	for _, in := range []string{
		"http://127.0.0.1:53821", "https://127.0.0.1:53821", "http://h", "https://h:8443",
	} {
		if _, err := validateUpstreamOrigin(in, UpstreamPortPolicy{AllowAnyPort: true}); err != nil {
			t.Errorf("permissive(%q) 意外报错: %v", in, err)
		}
	}
	for _, tc := range []struct{ in, wantErr string }{
		{"http://h:1234/v1", "path"}, {"http://u:p@h:1234", "userinfo"}, {"ftp://h:1234", "scheme"},
	} {
		if _, err := validateUpstreamOrigin(tc.in, UpstreamPortPolicy{AllowAnyPort: true}); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("permissive(%q): 期望错误含 %q, got %v", tc.in, tc.wantErr, err)
		}
	}
}

func TestValidateSecretStrings(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		wantErr  bool
	}{
		{"空 key", "", true},
		{"前导空白", " k", true},
		{"尾随空白", "k ", true},
		{"换行", "\nk", true},
		{"合法", "valid-key-123", false},
		{"内部空白放行（原始字节使用）", "k v", false},
	} {
		err := ValidateUpstreamAPIKey(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: ValidateUpstreamAPIKey(%q) err=%v, wantErr=%v", tc.name, tc.in, err, tc.wantErr)
		}
	}
	if err := ValidateAdminToken(" "); err == nil {
		t.Error("ValidateAdminToken(纯空白) 应报错")
	}
}

func TestBuildSnapshot(t *testing.T) {
	now := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	fields := map[string][]byte{
		SecretKeyUpstreamBaseURL: []byte("http://upstream.example:3000"),
		SecretKeyUpstreamAPIKey:  []byte("test-upstream-key-1"),
		SecretKeyAdminToken:      []byte("test-admin-token-1"),
	}
	snap, tok, err := buildSnapshot(fields, 7, 4096, now, UpstreamPortPolicy{})
	if err != nil {
		t.Fatalf("buildSnapshot: %v", err)
	}
	if snap.Generation != 7 || snap.UpstreamOrigin.String() != "http://upstream.example:3000" ||
		snap.UpstreamAPIKey != "test-upstream-key-1" || snap.MaxBodyBytes != 4096 || !snap.LoadedAt.Equal(now) {
		t.Fatalf("快照字段不符: %+v", snap)
	}
	if tok != "test-admin-token-1" {
		t.Fatalf("adminToken: %q", tok)
	}

	// 缺 admin-token / 坏 URL：fail-closed，且错误只含键名不含值
	bad := copyBytes(fields)
	delete(bad, SecretKeyAdminToken)
	if _, _, err := buildSnapshot(bad, 1, 0, now, UpstreamPortPolicy{}); err == nil || !strings.Contains(err.Error(), "admin token") {
		t.Errorf("缺 admin-token 应报错并指明键名, got %v", err)
	}
	bad2 := copyBytes(fields)
	bad2[SecretKeyUpstreamBaseURL] = []byte("http://h:3000/v1")
	if _, _, err := buildSnapshot(bad2, 1, 0, now, UpstreamPortPolicy{}); err == nil || !strings.Contains(err.Error(), "path") {
		t.Errorf("带 path 的 URL 应报错, got %v", err)
	}
	// 端口矩阵外（生产策略）：http 无端口 / https 非 443 → fail-closed
	bad3 := copyBytes(fields)
	bad3[SecretKeyUpstreamBaseURL] = []byte("http://upstream.example")
	if _, _, err := buildSnapshot(bad3, 1, 0, now, UpstreamPortPolicy{}); err == nil || !strings.Contains(err.Error(), "3000") {
		t.Errorf("http 无端口应被端口矩阵拒绝, got %v", err)
	}
	bad4 := copyBytes(fields)
	bad4[SecretKeyUpstreamBaseURL] = []byte("https://upstream.example:8443")
	if _, _, err := buildSnapshot(bad4, 1, 0, now, UpstreamPortPolicy{}); err == nil || !strings.Contains(err.Error(), "443") {
		t.Errorf("https :8443 应被端口矩阵拒绝, got %v", err)
	}
	// 同一内容在宽松策略下通过（矩阵由策略注入，其余校验不变）
	if _, _, err := buildSnapshot(bad4, 1, 0, now, UpstreamPortPolicy{AllowAnyPort: true}); err != nil {
		t.Errorf("permissive 下 https :8443 应通过, got %v", err)
	}
}

func TestKeyFingerprint(t *testing.T) {
	// 已知向量防算法漂移：sha256("test-key") hex 前 8 后 4
	sum := sha256.Sum256([]byte("test-key"))
	hex := fmt.Sprintf("%x", sum)
	want := "sha256:" + hex[:8] + "…" + hex[len(hex)-4:]
	if got := KeyFingerprint("test-key"); got != want {
		t.Fatalf("fingerprint = %q, want %q", got, want)
	}
	re := regexp.MustCompile(`^sha256:[0-9a-f]{8}…[0-9a-f]{4}$`)
	if !re.MatchString(KeyFingerprint("x")) {
		t.Fatal("fingerprint 格式不符合契约 pattern")
	}
	if KeyFingerprint("a") == KeyFingerprint("b") {
		t.Fatal("不同 key 指纹不应相同")
	}
}
