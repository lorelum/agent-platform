package httpapi

import (
	"io/fs"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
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
		if strings.HasSuffix(name, ".gz") || strings.HasSuffix(name, ".br") {
			http.NotFound(w, r)
			return
		}
		info, err := fs.Stat(files, name)
		if err != nil || info.IsDir() {
			api.ServeHTTP(w, r)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if strings.HasPrefix(path, "/assets/") {
			w.Header().Add("Vary", "Accept-Encoding")
			encoding, suffix := consoleEncoding(files, name, r)
			if encoding == "" {
				w.WriteHeader(http.StatusNotAcceptable)
				return
			}
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			if suffix != "" {
				w.Header().Set("Content-Encoding", encoding)
				w.Header().Set("Content-Type", mime.TypeByExtension(filepath.Ext(name)))
				asset := r.WithContext(r.Context())
				url := *r.URL
				url.Path += suffix
				asset.URL = &url
				static.ServeHTTP(encodedConsoleResponse{w, encoding}, asset)
				return
			}
		} else {
			w.Header().Set("Cache-Control", "no-cache")
			// A different build can have an older mtime. Revalidate the entry
			// point by returning its bytes, not by comparing build timestamps.
			if r.Header.Get("If-Modified-Since") != "" {
				r = r.Clone(r.Context())
				r.Header.Del("If-Modified-Since")
			}
		}
		static.ServeHTTP(w, r)
	})
}

func consoleEncoding(files fs.FS, name string, r *http.Request) (string, string) {
	weights := map[string]float64{}
	for _, line := range r.Header.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(line, ",") {
			token, param, has := strings.Cut(item, ";")
			q := 1.0
			if has {
				key, value, _ := strings.Cut(param, "=")
				n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if err != nil || !strings.EqualFold(strings.TrimSpace(key), "q") || !(n >= 0 && n <= 1) {
					n = 0
				}
				q = n
			}
			weights[strings.ToLower(strings.TrimSpace(token))] = q
		}
	}
	wild, hasWild := weights["*"]
	best, explicit := weights["identity"]
	encoding, suffix := "", ""
	if best > 0 {
		encoding = "identity"
	}
	if r.Header.Get("Range") == "" {
		for _, candidate := range []struct{ token, ext string }{{"gzip", ".gz"}, {"br", ".br"}} {
			q, ok := weights[candidate.token]
			if !ok {
				q = wild
			}
			if q <= 0 || q < best {
				continue
			}
			if info, err := fs.Stat(files, name+candidate.ext); err == nil && info.Mode().IsRegular() {
				best, encoding, suffix = q, candidate.token, candidate.ext
			}
		}
	}
	// Unlisted identity is the fallback unless excluded by *;q=0.
	if encoding == "" && !explicit && (!hasWild || wild > 0) {
		encoding = "identity"
	}
	return encoding, suffix
}

// net/http removes Content-Encoding on 304. Preserve the negotiated variant
// when a cache revalidates a compressed asset.
type encodedConsoleResponse struct {
	http.ResponseWriter
	encoding string
}

func (w encodedConsoleResponse) WriteHeader(code int) {
	if code == http.StatusNotModified {
		w.Header().Set("Content-Encoding", w.encoding)
	}
	w.ResponseWriter.WriteHeader(code)
}
