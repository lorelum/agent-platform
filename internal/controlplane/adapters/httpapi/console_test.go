package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestConsoleReloadAfterBuildTimestampMovesBack(t *testing.T) {
	build := time.Unix(1700000000, 0).UTC()
	handler := WithConsole(http.NotFoundHandler(), fstest.MapFS{
		"index.html": {ModTime: build, Data: []byte(`<script src="/assets/new.js"></script>`)},
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("If-Modified-Since", build.Add(time.Hour).Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/assets/new.js") {
		t.Fatalf("reload retained stale entry point: %d %s", rec.Code, rec.Body.String())
	}
}

func TestConsolePreservesAPIBoundaries(t *testing.T) {
	s := newTestServer(t, "test-token")
	files := fstest.MapFS{
		"index.html":         {Data: []byte(`<html><div id="root"></div></html>`)},
		"assets/app-abcd.js": {Data: []byte(`console.info("console")`)},
		"private.txt":        {Data: []byte("not a public route")},
	}
	handler := WithConsole(s.Handler(), files)
	for _, tc := range []struct {
		method, path string
		status       int
		body, cache  string
	}{
		{"GET", "/", 200, `<div id="root">`, "no-cache"},
		{"HEAD", "/", 200, "", "no-cache"},
		{"GET", "/assets/app-abcd.js", 200, `console.info`, "public, max-age=31536000, immutable"},
		{"GET", "/v1/auth/session", 401, `"error"`, ""},
		{"GET", "/v1/missing", 404, `"NOT_FOUND"`, ""},
		{"GET", "/api/retired", 404, `"NOT_FOUND"`, ""},
		{"POST", "/", 404, `"NOT_FOUND"`, ""},
		{"GET", "/private.txt", 404, `"NOT_FOUND"`, ""},
		{"GET", "/assets/", 404, `"NOT_FOUND"`, ""},
		{"GET", "/assets/missing.js", 404, `"NOT_FOUND"`, ""},
		{"GET", "/healthz", 200, `"ok"`, ""},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.body) {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.cache {
				t.Errorf("cache=%q", got)
			}
			if tc.method == http.MethodHead && rec.Body.Len() != 0 {
				t.Error("HEAD returned a body")
			}
		})
	}
	missing := WithConsole(s.Handler(), fstest.MapFS{})
	rec := httptest.NewRecorder()
	missing.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), `"NOT_FOUND"`) {
		t.Fatalf("missing console: %d %s", rec.Code, rec.Body.String())
	}
}

func TestConsoleNegotiation(t *testing.T) {
	mod := time.Unix(1700000000, 0).UTC()
	files := fstest.MapFS{"assets/a.js": {Data: []byte("plain"), ModTime: mod}, "assets/a.js.gz": {Data: []byte("gzip"), ModTime: mod}, "assets/a.js.br": {Data: []byte("br"), ModTime: mod}, "assets/orphan.js.gz": {}, "assets/b.js": {Data: []byte("plain")}}
	h := WithConsole(http.NotFoundHandler(), files)
	for _, tc := range []struct {
		accept, enc, method, extra string
		code                       int
		body                       string
	}{
		{"br, gzip", "br", "GET", "", 200, "br"}, {"br;q=0.2, gzip;q=1", "gzip", "GET", "", 200, "gzip"},
		{"br;q=0, gzip", "gzip", "GET", "", 200, "gzip"}, {"", "", "GET", "", 200, "plain"}, {"*;q=0", "", "GET", "", 406, ""},
		{"gzip", "gzip", "HEAD", "", 200, ""}, {"br", "br", "GET", "conditional", 304, ""},
		{"br", "", "GET", "range", 206, "pl"}, {"br, identity;q=0", "", "GET", "range", 406, ""},
		{"identity;q=1,br;q=0.5", "", "GET", "", 200, "plain"}, {"*;q=0, GZIP;q=0.4", "gzip", "GET", "", 200, "gzip"},
	} {
		r := httptest.NewRequest(tc.method, "/assets/a.js", nil)
		if tc.accept != "" {
			r.Header.Set("Accept-Encoding", tc.accept)
		}
		if tc.extra == "range" {
			r.Header.Set("Range", "bytes=0-1")
		}
		if tc.extra == "conditional" {
			r.Header.Set("If-Modified-Since", mod.Format(http.TimeFormat))
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code || w.Body.String() != tc.body || w.Header().Get("Content-Encoding") != tc.enc || w.Header().Get("Vary") != "Accept-Encoding" || w.Header().Get("X-Content-Type-Options") != "nosniff" || (w.Code == 200 && (!strings.Contains(w.Header().Get("Content-Type"), "javascript") || !strings.Contains(w.Header().Get("Cache-Control"), "immutable"))) {
			t.Errorf("%+v: %d %v %q", tc, w.Code, w.Header(), w.Body.String())
		}
	}
	for name, want := range map[string]int{"a.js.br": 404, "a.js.gz": 404, "orphan.js": 404, "b.js": 200} {
		r := httptest.NewRequest("GET", "/assets/"+name, nil)
		r.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s: %d %v", name, w.Code, w.Header())
		}
	}
}
