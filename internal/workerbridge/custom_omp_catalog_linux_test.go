package workerbridge

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lorelum/agent-platform/internal/workerprotocol"
)

func TestCustomOMPCatalogReadsCurrentProjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom-omp.json")
	v1 := json.RawMessage(`{"definition":{"revision":1},"files":{"private.md":"one"}}`)
	v2 := json.RawMessage(`{"definition":{"revision":2},"files":{"private.md":"two"}}`)
	for _, catalog := range [][]json.RawMessage{{v1}, {v1, v2}} {
		data, err := json.Marshal(catalog)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".next", data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".next", path); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		serveCustomOMPCatalog(w, httptest.NewRequest(http.MethodGet, workerprotocol.CustomOMPCatalogEndpoint, nil), path)
		var want, got []string
		for _, bundle := range catalog {
			want = append(want, fmt.Sprintf("%x", sha256.Sum256(bundle)))
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK || !slices.Equal(got, want) {
			t.Fatalf("want only current digests %v, got %s (%d): %v", want, w.Body, w.Code, err)
		}
	}
}
