package httpapi

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestPaseoAdmissionRejectsLegacyCentral(t *testing.T) {
	uri, err := url.Parse(paseoCentralIdentity)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{URIs: []*url.URL{uri}}
	// The listener verifies the certificate chain before handing the request to HTTP.
	state := &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	handler := NewPaseoAdmissionHandler(nil)
	r := httptest.NewRequest(http.MethodPost, "/internal/paseo/v1/remote-admit", strings.NewReader(`{"host":"ctr-0123456789ab.example.test","password":"fixture"}`))
	r.TLS = state
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var refusal struct{ Code string }
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("decode admission refusal: %v", err)
	}
	if w.Code != http.StatusBadRequest || refusal.Code != "incompatible_admission_protocol" {
		t.Fatalf("legacy admission returned HTTP %d (%q)", w.Code, refusal.Code)
	}
}
