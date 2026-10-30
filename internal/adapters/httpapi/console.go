package httpapi

import (
	"io/fs"
	"net/http"
	"strings"
)

// WithConsole serves the built console on the API origin, without turning unknown
// API paths into HTML or exposing directory listings. Source-only API development
// still works when the production console directory is absent.
func WithConsole(api http.Handler, files fs.FS) http.Handler {
	static := http.FileServer(http.FS(files))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) ||
			(path != "/" && path != "/index.html" && !strings.HasPrefix(path, "/assets/")) {
			api.ServeHTTP(w, r)
			return
		}
		name := strings.TrimPrefix(path, "/")
		if name == "" {
			name = "index.html"
		}
		info, err := fs.Stat(files, name)
		if err != nil || info.IsDir() {
			api.ServeHTTP(w, r)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if strings.HasPrefix(path, "/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		static.ServeHTTP(w, r)
	})
}
