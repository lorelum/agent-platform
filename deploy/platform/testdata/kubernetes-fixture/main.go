package main

import (
	"log"
	"net/http"
	"os"
	"time"
)

// This test-only process shares the control-plane container's network namespace.
func main() {
	token := os.Getenv("CONTROL_PLANE_K8S_TOKEN")
	if token == "" {
		log.Fatal("CONTROL_PLANE_K8S_TOKEN is required")
	}
	server := &http.Server{
		Addr:              ":18081",
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/agents/secrets" && r.Header.Get("Authorization") == "Bearer "+token {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"SecretList","metadata":{},"items":[]}`))
				return
			}
			http.NotFound(w, r)
		}),
	}
	if err := server.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
