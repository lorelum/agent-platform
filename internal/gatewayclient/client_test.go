package gatewayclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPClientRoutesAndAuth(t *testing.T) {
	var adminAuth, dataAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/admin/config":
			adminAuth = r.Header.Get("Authorization")
			if r.Method == http.MethodPut {
				w.WriteHeader(http.StatusAccepted)
			}
			_, _ = w.Write([]byte("{\"upstreamBaseURL\":\"https://api.example.com\",\"apiKey\":{\"configured\":true,\"fingerprint\":\"sha256:12345678…abcd\"},\"generation\":2,\"loadedAt\":\"2026-09-10T00:00:00Z\",\"persistence\":{\"status\":\"pending\",\"resourceVersion\":\"2\",\"lastError\":\"\"}}"))
		case "/v1/models":
			dataAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte("{\"data\":[{\"id\":\"model-a\"}]}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := NewHTTPClient(server.URL, server.URL, "fixture-value", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	view, err := client.GetConfig(context.Background())
	if err != nil || view.Generation != 2 || view.APIKey.Fingerprint == nil {
		t.Fatalf("config=%+v err=%v", view, err)
	}
	base := "https://api.example.com"
	key := "write-only-key"
	updated, err := client.UpdateConfig(context.Background(), ConfigUpdate{UpstreamBaseURL: &base, APIKey: &key})
	if err != nil || updated.Generation != 2 {
		t.Fatalf("updated=%+v err=%v", updated, err)
	}
	models, err := client.ListModels(context.Background())
	if err != nil || string(models) != "{\"data\":[{\"id\":\"model-a\"}]}" {
		t.Fatalf("models=%s err=%v", models, err)
	}
	if adminAuth != "Bearer fixture-value" {
		t.Fatalf("admin auth=%q", adminAuth)
	}
	if dataAuth != "" {
		t.Fatalf("data request unexpectedly had auth=%q", dataAuth)
	}
}

func TestHTTPClientMissingTokenFailsClosed(t *testing.T) {
	client, err := NewHTTPClient("http://gateway-admin-v2:8081", "http://gateway:8080", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetConfig(context.Background())
	var gatewayErr *Error
	if !errors.As(err, &gatewayErr) || !errors.Is(gatewayErr.Err, ErrNotConfigured) || gatewayErr.Status != http.StatusServiceUnavailable {
		t.Fatalf("err=%v", err)
	}
}

func TestHTTPClientRejectsOversizeConfig(t *testing.T) {
	client, err := NewHTTPClient("http://gateway-admin-v2:8081", "http://gateway:8080", "fixture-value", nil)
	if err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("x", MaxConfigBodyBytes)
	_, err = client.UpdateConfig(context.Background(), ConfigUpdate{APIKey: &large})
	var gatewayErr *Error
	if !errors.As(err, &gatewayErr) || gatewayErr.Status != http.StatusBadRequest {
		t.Fatalf("err=%v", err)
	}
}

func TestHTTPClientDoesNotRetainRemoteErrorBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("sensitive-body-should-not-appear"))
	}))
	defer server.Close()
	client, err := NewHTTPClient(server.URL, server.URL, "fixture-value", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.GetConfig(context.Background())
	if err == nil || strings.Contains(err.Error(), "should-not-appear") {
		t.Fatalf("err=%v", err)
	}
}

func TestNewHTTPClientRejectsURLPath(t *testing.T) {
	if _, err := NewHTTPClient("http://gateway:8081/admin", "http://gateway:8080", "token", nil); err == nil {
		t.Fatal("URL path should be rejected")
	}
}
