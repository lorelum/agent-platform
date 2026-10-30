package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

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
