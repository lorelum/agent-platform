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
	matrix := UpstreamMatrixPolicy{ClusterServiceCIDRs: []netip.Prefix{netip.MustParsePrefix("10.43.0.0/16")}}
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
		{"http 集群 Service DNS", "http://relay-service.namespace.svc", "", "http://relay-service.namespace.svc"},
		{"http 集群 Service DNS 显式 80 规范化为裸 host", "http://relay-service.namespace.svc:80", "", "http://relay-service.namespace.svc"},
		{"http 集群 Service DNS 3000", "http://relay-service.namespace.svc:3000", "", "http://relay-service.namespace.svc:3000"},
		{"http cluster.local", "http://relay-service.namespace.svc.cluster.local", "", "http://relay-service.namespace.svc.cluster.local"},
		{"http 裸尾斜杠", "http://relay-service.namespace.svc:3000/", "", "http://relay-service.namespace.svc:3000"},
		{"http ClusterIP 无端口", "http://10.43.229.28", "", "http://10.43.229.28"},
		{"http ClusterIP 80 规范化为裸 host", "http://10.43.229.28:80", "", "http://10.43.229.28"},
		{"http ClusterIP 3000", "http://10.43.229.28:3000", "", "http://10.43.229.28:3000"},
		{"非法 scheme", "ftp://h", "scheme", ""},
		{"host 为空", "http://", "host", ""},
		{"空 hostname（只有端口）拒绝", "http://:3000", "host", ""},
		{"空 hostname https :443 拒绝", "https://:443", "host", ""},
		{"空 hostname 裸 https 拒绝", "https://:", "host", ""},
		{"https 显式空端口（尾冒号）拒绝", "https://api.example.com:", "端口为空", ""},
		{"http 显式空端口（尾冒号）拒绝", "http://relay-service.namespace.svc:", "端口为空", ""},
		{"userinfo", "http://u:p@relay-service.namespace.svc:3000", "userinfo", ""},
		{"带 path", "http://relay-service.namespace.svc:3000/v1", "path", ""},
		{"带 query", "http://relay-service.namespace.svc:3000?q=1", "query", ""},
		{"带 fragment", "http://relay-service.namespace.svc:3000#f", "fragment", ""},
		{"空串", "", "scheme", ""},
		{"http Service DNS 标签不足拒绝", "http://relay.svc", "Service DNS", ""},
		{"http 公共域名拒绝", "http://api.example.com", "Service DNS", ""},
		{"http 非集群私网 literal 拒绝", "http://10.1.2.3:3000", "ClusterIP", ""},
		{"http Service CIDR 外 literal 拒绝", "http://10.44.1.2:3000", "ClusterIP", ""},
		{"http 公网 literal 拒绝", "http://203.0.113.7:3000", "ClusterIP", ""},
		{"http 环回 literal 拒绝", "http://127.0.0.1:3000", "ClusterIP", ""},
		{"http 非法端口拒绝", "http://relay-service.namespace.svc:8443", "80 或 3000", ""},
		{"https :8443 拒绝", "https://h:8443", "443", ""},
		{"https :3000 拒绝", "https://h:3000", "443", ""},
		{"https 私网 literal 拒绝", "https://10.43.229.28", "矩阵", ""},
		{"https 172.18 拒绝（私网 except）", "https://172.18.0.5", "矩阵", ""},
		{"https 192.168/16 literal 拒绝", "https://192.168.1.5", "矩阵", ""},
		{"https 环回 literal 拒绝", "https://127.0.0.1", "矩阵", ""},
		{"https 链路本地 literal 拒绝", "https://169.254.1.1", "矩阵", ""},
		{"IPv6 literal 拒绝", "https://[2001:db8::1]", "IPv6", ""},
		{"IPv6 literal 显式 443 拒绝", "https://[2001:db8::1]:443", "IPv6", ""},
		{"IPv4-mapped IPv6 按 IPv6 拒绝（私网）", "https://[::ffff:10.0.0.1]", "IPv6", ""},
		{"IPv4-mapped IPv6 公网拒绝", "https://[::ffff:8.8.8.8]", "IPv6", ""},
		{"http mapped IPv6 网段仍拒绝（IPv6 判定在先）", "http://[::ffff:10.43.0.1]:3000", "IPv6", ""},
	}
	for _, tc := range cases {
		u, err := validateUpstreamOrigin(tc.in, matrix)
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

func TestHTTP80EquivalentToBareHost(t *testing.T) {
	matrix := UpstreamMatrixPolicy{ClusterServiceCIDRs: []netip.Prefix{netip.MustParsePrefix("10.43.0.0/16")}}
	bare, err := validateUpstreamOrigin("http://relay-service.namespace.svc", matrix)
	if err != nil {
		t.Fatalf("bare host: %v", err)
	}
	explicit, err := validateUpstreamOrigin("http://relay-service.namespace.svc:80", matrix)
	if err != nil {
		t.Fatalf("explicit :80: %v", err)
	}
	if bare.String() != explicit.String() {
		t.Fatalf("bare=%q explicit=%q: 无端口与 :80 必须是同一规范形", bare.String(), explicit.String())
	}
}
func TestUpstreamHostNormalization(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"http://RELAY.NS.SVC.", "http://relay.ns.svc"},
		{"http://RELAY.NS.SVC.:80", "http://relay.ns.svc"},
		{"http://RELAY.NS.SVC.:3000", "http://relay.ns.svc:3000"},
		{"https://RELAY.EXAMPLE.COM.", "https://relay.example.com"},
		{"https://RELAY.EXAMPLE.COM.:443", "https://relay.example.com"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := validateUpstreamOrigin(tc.input, UpstreamMatrixPolicy{})
			if err != nil {
				t.Fatal(err)
			}
			if got.String() != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClusterIPRequiresServiceCIDR(t *testing.T) {
	_, err := validateUpstreamOrigin("http://10.43.229.28:3000", UpstreamMatrixPolicy{})
	if err == nil || !strings.Contains(err.Error(), "ClusterIP") {
		t.Fatalf("未注入 Service CIDR 时 ClusterIP 必须拒绝, got %v", err)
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
		SecretKeyUpstreamBaseURL: []byte("http://upstream.infra-prod.svc:3000"),
		SecretKeyUpstreamAPIKey:  []byte("test-upstream-key-1"),
		SecretKeyAdminToken:      []byte("test-admin-token-1"),
	}
	snap, tok, err := buildSnapshot(fields, 7, 4096, now, UpstreamMatrixPolicy{})
	if err != nil {
		t.Fatalf("buildSnapshot: %v", err)
	}
	if snap.Generation != 7 || snap.Responses.Origin.String() != "http://upstream.infra-prod.svc:3000" ||
		snap.Responses.APIKey != "test-upstream-key-1" || snap.MaxBodyBytes != 4096 || !snap.LoadedAt.Equal(now) {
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
	// 端口矩阵外（生产策略）：http 非 80/3000 → fail-closed
	bad3 := copyBytes(fields)
	bad3[SecretKeyUpstreamBaseURL] = []byte("http://upstream.infra-prod.svc:8080")
	if _, _, err := buildSnapshot(bad3, 1, 0, now, UpstreamMatrixPolicy{}); err == nil || !strings.Contains(err.Error(), "80 或 3000") {
		t.Errorf("http :8080 应被端口矩阵拒绝, got %v", err)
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
