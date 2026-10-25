package omp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDiscoverModelsDirectBoundedRequest(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/models" {
			t.Errorf("path=%s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m-b"},{"id":"m-a"},{"id":"m-b"}]}`))
	}))
	defer server.Close()
	modelsYAML := "providers:\n  unused:\n    baseUrl: http://127.0.0.1:1\n  main:\n    baseUrl: " + server.URL + "/v1\n    apiKey: synthetic-credential\n"
	provider, models, err := DiscoverModels(context.Background(), modelsYAML, "main")
	if err != nil {
		t.Fatal(err)
	}
	if provider != "main" || gotAuth != "Bearer synthetic-credential" || len(models) != 2 || models[0] != "m-a" || models[1] != "m-b" {
		t.Fatalf("provider=%s auth=%q models=%v", provider, gotAuth, models)
	}
}

func TestDiscoverModelsRejectsRedirectAndDoesNotLeakBody(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	modelsYAML := "providers:\n  main:\n    baseUrl: " + redirect.URL + "\n    apiKey: synthetic-credential\n"
	if _, _, err := DiscoverModels(context.Background(), modelsYAML, ""); !errors.Is(err, ErrDiscovery) || strings.Contains(err.Error(), "synthetic-credential") {
		t.Fatalf("redirect admitted or leaked: %v", err)
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"secret upstream body"},"echo":"synthetic-credential"}`))
	}))
	defer failing.Close()
	modelsYAML = "providers:\n  main:\n    baseUrl: " + failing.URL + "\n    apiKey: synthetic-credential\n"
	_, _, err := DiscoverModels(context.Background(), modelsYAML, "")
	if !errors.Is(err, ErrDiscovery) || strings.Contains(err.Error(), "secret upstream body") || strings.Contains(err.Error(), "synthetic-credential") {
		t.Fatalf("upstream body leaked: %v", err)
	}
}

func TestDiscoverModelsRejectsUnsafeURL(t *testing.T) {
	for _, baseURL := range []string{"file:///tmp/x", "https://user:pass@example.test", "https://example.test/?key=1", "example.test/v1"} {
		modelsYAML := "providers:\n  main:\n    baseUrl: " + baseURL + "\n"
		if _, _, err := DiscoverModels(context.Background(), modelsYAML, ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%q admitted: %v", baseURL, err)
		}
	}
}

func TestDiscoverModelsTimesOut(t *testing.T) {
	block := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer block.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	modelsYAML := fmt.Sprintf("providers:\n  main:\n    baseUrl: %s\n", block.URL)
	if _, _, err := DiscoverModels(ctx, modelsYAML, ""); !errors.Is(err, ErrDiscoveryTimeout) && !errors.Is(err, ErrDiscovery) {
		t.Fatalf("timeout classification: %v", err)
	}
}
