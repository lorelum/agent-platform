package daemonv1

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"net/url"
	"testing"
	"time"
)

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
