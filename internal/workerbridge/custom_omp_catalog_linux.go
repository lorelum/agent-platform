package workerbridge

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
)

const customOMPCatalog = "/etc/codex-config/custom-omp.json"

// Read through the same kubelet projection as the native runner. Return digests, never bundle contents.
func serveCustomOMPCatalog(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	hashes := make([]string, 0)
	file, err := os.Open(path)
	if err == nil {
		defer file.Close()
		const maxProjection = 512 << 10
		data, readErr := io.ReadAll(io.LimitReader(file, maxProjection+1))
		var bundles []json.RawMessage
		if readErr != nil || len(data) > maxProjection || json.Unmarshal(data, &bundles) != nil || len(bundles) > 16 {
			http.Error(w, "Custom OMP projection unavailable", http.StatusServiceUnavailable)
			return
		}
		for _, bundle := range bundles {
			hashes = append(hashes, fmt.Sprintf("%x", sha256.Sum256(bundle)))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		http.Error(w, "Custom OMP projection unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(hashes)
}
