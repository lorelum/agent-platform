package gateway

import (
	"crypto/sha256"
	"fmt"
	"net/netip"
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
		{"https 域名", "https://api.example.com", "", "https://api.example.com"},
		{"https 公网 literal", "https://203.0.113.7", "", "https://203.0.113.7"},
		{"https 显式 443 规范化为裸 host", "https://api.example.com:443", "", "https://api.example.com"},
		{"https 裸尾斜杠", "https://api.example.com/", "", "https://api.example.com"},
		{"裸尾斜杠视作 origin", "http://h:3000/", "", "http://h:3000"},
		{"非法 scheme", "ftp://h", "scheme", ""},
		{"host 为空", "http://", "host", ""},
		{"空 hostname（只有端口）拒绝", "http://:3000", "host", ""},
		{"空 hostname https :443 拒绝", "https://:443", "host", ""},
		{"空 hostname 裸 https 拒绝", "https://:", "host", ""},
		{"https 显式空端口（尾冒号）拒绝", "https://api.example.com:", "端口为空", ""},
		{"http 显式空端口（尾冒号）拒绝", "http://h:", "端口为空", ""},
		{"userinfo", "http://u:p@h:3000", "userinfo", ""},
		{"带 path", "http://h:3000/v1", "path", ""},
		{"带 query", "http://h:3000?q=1", "query", ""},
		{"带 fragment", "http://h:3000#f", "fragment", ""},
		{"空串", "", "scheme", ""},
		// 端口矩阵（ADR 0004，零值策略 = 生产默认）：
		// http 仅显式 :3000；https 仅默认/显式 443
		{"http 无端口（默认 80）拒绝", "http://h", "3000", ""},
		{"http :80 拒绝", "http://h:80", "3000", ""},
		{"http :8443 拒绝", "http://h:8443", "3000", ""},
		{"https :8443 拒绝", "https://h:8443", "443", ""},
		{"https :3000 拒绝", "https://h:3000", "443", ""},
		// 地址类别矩阵（ADR 0004，与 NP 同源；零值策略未注入节点 IP——
		// http literal 仅 172.18.0.0/16 DNAT 网段，公网/私网节点类均拒，
		// 节点放行见 TestValidateUpstreamOriginLegacyNodeIP）
		{"http 172.18 DNAT 网段放行", "http://172.18.0.5:3000", "", "http://172.18.0.5:3000"},
		{"http 公网 literal 拒绝（未注入节点）", "http://203.0.113.7:3000", "矩阵", ""},
		{"https 172.18 拒绝（例外仅限 http）", "https://172.18.0.5", "矩阵", ""},
		{"http 10/8 literal 拒绝", "http://10.1.2.3:3000", "矩阵", ""},
		{"https 10/8 literal 拒绝", "https://10.1.2.3", "矩阵", ""},
		{"https 192.168/16 literal 拒绝", "https://192.168.1.5", "矩阵", ""},
		{"https 环回 literal 拒绝", "https://127.0.0.1", "矩阵", ""},
		{"https 链路本地 literal 拒绝", "https://169.254.1.1", "矩阵", ""},
		{"IPv6 literal 拒绝", "https://[2001:db8::1]", "IPv6", ""},
		{"IPv6 literal 显式 443 拒绝", "https://[2001:db8::1]:443", "IPv6", ""},
		{"IPv4-mapped IPv6 按 IPv6 拒绝（私网）", "https://[::ffff:10.0.0.1]", "IPv6", ""},
		{"IPv4-mapped IPv6 公网拒绝", "https://[::ffff:8.8.8.8]", "IPv6", ""},
		{"IPv4-mapped IPv6 公网拒绝 2", "https://[::ffff:203.0.113.7]", "IPv6", ""},
		{"http mapped IPv6 DNAT 网段仍拒绝", "http://[::ffff:172.18.0.5]:3000", "IPv6", ""},
	}
	for _, tc := range cases {
		u, err := validateUpstreamOrigin(tc.in, UpstreamMatrixPolicy{})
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

// TestValidateUpstreamOriginPermissive：Permissive 仅逃逸矩阵（httptest 随机端口/127.0.0.1，
// 含私网 literal），origin-only 其余检查（scheme/userinfo/path/query）仍然全部生效。
func TestValidateUpstreamOriginPermissive(t *testing.T) {
	for _, in := range []string{
		"http://127.0.0.1:53821", "https://127.0.0.1:53821", "http://h", "https://h:8443",
	} {
		if _, err := validateUpstreamOrigin(in, UpstreamMatrixPolicy{Permissive: true}); err != nil {
			t.Errorf("permissive(%q) 意外报错: %v", in, err)
		}
	}
	for _, tc := range []struct{ in, wantErr string }{
		{"http://h:1234/v1", "path"}, {"http://u:p@h:1234", "userinfo"}, {"ftp://h:1234", "scheme"},
	} {
		if _, err := validateUpstreamOrigin(tc.in, UpstreamMatrixPolicy{Permissive: true}); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("permissive(%q): 期望错误含 %q, got %v", tc.in, tc.wantErr, err)
		}
	}
}

// TestValidateUpstreamOriginLegacyNodeIP（评审 F1）：节点 IP 注入后，
// http literal 的允许集合 = {注入节点 IP, 172.18.0.0/16}——与 NP :3000
// 规则（__NODE_IP__/32 + docker 网段）同源；未注入时节点类地址一律拒绝。
func TestValidateUpstreamOriginLegacyNodeIP(t *testing.T) {
	privNode := UpstreamMatrixPolicy{LegacyNodeIP: netip.MustParseAddr("10.0.0.5")}
	pubNode := UpstreamMatrixPolicy{LegacyNodeIP: netip.MustParseAddr("203.0.113.7")}

	// 私网节点（k3s InternalIP 常见形态，bootstrap-secrets.sh 默认产物）
	if u, err := validateUpstreamOrigin("http://10.0.0.5:3000", privNode); err != nil || u.String() != "http://10.0.0.5:3000" {
		t.Errorf("注入节点 IP 应放行: u=%v err=%v", u, err)
	}
	// 同私网段但非节点：拒绝
	if _, err := validateUpstreamOrigin("http://10.0.0.6:3000", privNode); err == nil {
		t.Error("非节点私网 http literal 应拒绝")
	}
	// 公网节点注入：放行（生产当前形态——VPS 公网 InternalIP）
	if _, err := validateUpstreamOrigin("http://203.0.113.7:3000", pubNode); err != nil {
		t.Errorf("注入公网节点 IP 应放行: %v", err)
	}
	// 公网非节点 http literal：仍拒绝（NP :3000 不放行任意公网）
	if _, err := validateUpstreamOrigin("http://203.0.113.7:3000", privNode); err == nil {
		t.Error("公网非节点 http literal 应拒绝")
	}
	// DNAT 网段与注入无关，照旧放行
	if _, err := validateUpstreamOrigin("http://172.18.0.5:3000", privNode); err != nil {
		t.Errorf("DNAT 网段应放行: %v", err)
	}
	// 未注入（零值）：节点类私网地址拒绝——bootstrap 默认值依赖 manifest 注入
	if _, err := validateUpstreamOrigin("http://10.0.0.5:3000", UpstreamMatrixPolicy{}); err == nil {
		t.Error("未注入节点 IP 时私网 http literal 应拒绝")
	}
	// LegacyNodeIP 只影响 http：https 公网照常放行、私网照常拒
	if _, err := validateUpstreamOrigin("https://203.0.113.7", privNode); err != nil {
		t.Errorf("https 公网不受 LegacyNodeIP 影响: %v", err)
	}
	if _, err := validateUpstreamOrigin("https://10.0.0.5", privNode); err == nil {
		t.Error("https 私网应拒绝（LegacyNodeIP 是 http 例外）")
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
	snap, tok, err := buildSnapshot(fields, 7, 4096, now, UpstreamMatrixPolicy{})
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
	if _, _, err := buildSnapshot(bad, 1, 0, now, UpstreamMatrixPolicy{}); err == nil || !strings.Contains(err.Error(), "admin token") {
		t.Errorf("缺 admin-token 应报错并指明键名, got %v", err)
	}
	bad2 := copyBytes(fields)
	bad2[SecretKeyUpstreamBaseURL] = []byte("http://h:3000/v1")
	if _, _, err := buildSnapshot(bad2, 1, 0, now, UpstreamMatrixPolicy{}); err == nil || !strings.Contains(err.Error(), "path") {
		t.Errorf("带 path 的 URL 应报错, got %v", err)
	}
	// 端口矩阵外（生产策略）：http 无端口 / https 非 443 → fail-closed
	bad3 := copyBytes(fields)
	bad3[SecretKeyUpstreamBaseURL] = []byte("http://upstream.example")
	if _, _, err := buildSnapshot(bad3, 1, 0, now, UpstreamMatrixPolicy{}); err == nil || !strings.Contains(err.Error(), "3000") {
		t.Errorf("http 无端口应被端口矩阵拒绝, got %v", err)
	}
	bad4 := copyBytes(fields)
	bad4[SecretKeyUpstreamBaseURL] = []byte("https://upstream.example:8443")
	if _, _, err := buildSnapshot(bad4, 1, 0, now, UpstreamMatrixPolicy{}); err == nil || !strings.Contains(err.Error(), "443") {
		t.Errorf("https :8443 应被端口矩阵拒绝, got %v", err)
	}
	// 同一内容在宽松策略下通过（矩阵由策略注入，其余校验不变）
	if _, _, err := buildSnapshot(bad4, 1, 0, now, UpstreamMatrixPolicy{Permissive: true}); err != nil {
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
