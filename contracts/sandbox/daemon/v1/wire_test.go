package daemonv1

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"net/url"
	"testing"
	"time"
)

func TestReadyRejectsInvalidExplicitExecLimit(t *testing.T) {
	for _, raw := range []string{"null", "0", "-1", "3599", "25201", "3600.5", `"7200"`} {
		var ready ReadyResponse
		if err := json.Unmarshal([]byte(`{"execMaxTimeoutSeconds":`+raw+`}`), &ready); err == nil {
			t.Errorf("accepted invalid limit %s", raw)
		}
	}
}

func TestSandboxIDAndIdentityHelpers(t *testing.T) {
	valid := "11111111-1111-4111-8111-111111111111"
	if !IsValidSandboxID(valid) {
		t.Fatalf("expected valid UUID %q", valid)
	}
	for _, bad := range []string{"", "11111111-1111-4111-8111-11111111111G", "11111111-1111-4111-8111-11111111111A", "not-a-uuid", "../escape"} {
		if IsValidSandboxID(bad) {
			t.Fatalf("expected invalid UUID %q", bad)
		}
	}
	if got, want := InstanceSPIFFE(valid), "spiffe://agent-platform/sandbox/instance/"+valid; got != want {
		t.Fatalf("InstanceSPIFFE = %q, want %q", got, want)
	}
	if got, want := InstanceSNI(valid), valid+".sandbox.ap.internal"; got != want {
		t.Fatalf("InstanceSNI = %q, want %q", got, want)
	}
}

func TestVerifyPeerIdentityRequiresExclusiveEKU(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	makeCert := func(ekus []x509.ExtKeyUsage) *x509.Certificate {
		u, _ := url.Parse(CPClientSPIFFE)
		tmpl := &x509.Certificate{
			NotBefore:   time.Now().Add(-time.Minute),
			NotAfter:    time.Now().Add(time.Hour),
			ExtKeyUsage: ekus,
			URIs:        []*url.URL{u},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}

	good := makeCert([]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	if err := VerifyPeerIdentity(good, CPClientSPIFFE, x509.ExtKeyUsageClientAuth); err != nil {
		t.Fatalf("expected valid peer identity: %v", err)
	}
	if err := VerifyPeerIdentity(good, CPClientSPIFFE, x509.ExtKeyUsageServerAuth); err == nil {
		t.Fatal("expected EKU mismatch error")
	}
	if err := VerifyPeerIdentity(good, InstanceSPIFFE("11111111-1111-4111-8111-111111111111"), x509.ExtKeyUsageClientAuth); err == nil {
		t.Fatal("expected SPIFFE URI mismatch error")
	}
	// Mixed ServerAuth + ClientAuth must be rejected.
	mixed := makeCert([]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth})
	if err := VerifyPeerIdentity(mixed, CPClientSPIFFE, x509.ExtKeyUsageClientAuth); err == nil {
		t.Fatal("expected mixed-EKU certificate to be rejected")
	}
}

func TestA5WireValidationAndStrictParsers(t *testing.T) {
	// Cwd normalization and safety boundaries.
	if got, err := NormalizeExecCwd("/work/workspace/"); err != nil || got != "/work/workspace" {
		t.Fatalf("NormalizeExecCwd trailing slash = %q err=%v", got, err)
	}
	for _, bad := range []string{"", "work/workspace", "/etc", "/work/.staging", "/work/.staging/sub", "/work/workspace/../inputs", "/work//workspace", "/work/workspace\x00"} {
		if _, err := NormalizeExecCwd(bad); err == nil {
			t.Fatalf("expected invalid cwd %q to be rejected", bad)
		}
	}

	// TemplateEnv base64 round-trip and reserved key rejection.
	b64, err := EncodeTemplateEnvB64(map[string]string{"FOO": "$(BAR)", "PATH": "/custom:/bin"})
	if err != nil {
		t.Fatalf("EncodeTemplateEnvB64: %v", err)
	}
	env, err := DecodeTemplateEnvB64(b64)
	if err != nil || env["FOO"] != "$(BAR)" || env["PATH"] != "/custom:/bin" {
		t.Fatalf("DecodeTemplateEnvB64 = %+v err=%v", env, err)
	}
	for _, reserved := range []string{"HOME", "TMPDIR", "AP_DAEMON_SANDBOX_ID", "ap_gateway_token"} {
		if err := ValidateExecEnv(map[string]string{reserved: "x"}); err == nil {
			t.Fatalf("expected reserved env %q to be rejected", reserved)
		}
	}

	// Stdin base64 empty & invalid checks.
	raw, sha, err := DecodeExecStdinBase64("")
	if err != nil || len(raw) != 0 || sha != EmptyBytesSHA256 {
		t.Fatalf("empty stdin decode = len:%d sha:%s err:%v", len(raw), sha, err)
	}
	if _, _, err := DecodeExecStdinBase64("not base64!!!"); err == nil {
		t.Fatal("expected invalid base64 to be rejected")
	}

	// Strict kill request parser.
	if g, err := ParseStrictExecKillRequest(nil); err != nil || g != DefaultGraceSeconds {
		t.Fatalf("empty kill request = %d err=%v", g, err)
	}
	for _, bad := range []string{`{"gracePeriodSeconds":11}`, `{"gracePeriodSeconds":null}`, `{"gracePeriodSeconds":1.5}`, `{"gracePeriodSeconds":1,"gracePeriodSeconds":2}`, `{"extra":1}`} {
		if _, err := ParseStrictExecKillRequest([]byte(bad)); err == nil {
			t.Fatalf("expected bad kill JSON %s to fail", bad)
		}
	}
}
