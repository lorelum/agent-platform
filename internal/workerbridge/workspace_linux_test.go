package workerbridge

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWorkspaceRead(t *testing.T) {
	rootA, rootB := t.TempDir(), t.TempDir()
	stamp := time.Date(2026, 1, 2, 3, 4, 5, 123000000, time.UTC)
	for root, body := range map[string]string{rootA: "a\x00\xff", rootB: "from B"} {
		if err := os.MkdirAll(filepath.Join(root, "project", "empty"), 0700); err != nil {
			t.Fatal(err)
		}
		name := filepath.Join(root, "project", "same file")
		if err := os.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	project := filepath.Join(rootA, "project")
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "outside-secret"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"z-outside": outside, "outside-file": filepath.Join(outside, "outside-secret"), "local-link": "same file",
	} {
		if err := os.Symlink(target, filepath.Join(project, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mkfifo(filepath.Join(project, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(project, "large")
	if err := os.WriteFile(large, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(large, maxWorkspaceFileBytes+1); err != nil {
		t.Fatal(err)
	}
	crowded := filepath.Join(project, "crowded")
	if err := os.Mkdir(crowded, 0700); err != nil {
		t.Fatal(err)
	}
	for i := range maxWorkspaceEntries {
		if err := os.WriteFile(filepath.Join(crowded, fmt.Sprintf("%04d", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}

	serverTLS, central, wrongRole, wrongPurpose := testTLS(t, "pod-a")
	serverTLSB, centralB, _, _ := testTLS(t, "pod-b")
	start := func(uid, root string, tlsConfig *tls.Config) *httptest.Server {
		b := &bridge{ctx: t.Context(), uid: uid, workspace: root, workspaceSlots: make(chan struct{}, maxWorkspaceRequests)}
		s := httptest.NewUnstartedServer(http.HandlerFunc(b.serve))
		s.TLS = tlsConfig
		s.StartTLS()
		t.Cleanup(s.Close)
		return s
	}
	a, b := start("pod-a", rootA, serverTLS), start("pod-b", rootB, serverTLSB)
	clientA, clientB := workspaceClient(t, central), workspaceClient(t, centralB)
	for _, cert := range []*tls.Certificate{nil, wrongRole, wrongPurpose} {
		cfg := central.Clone()
		cfg.Certificates = nil
		if cert != nil {
			cfg.Certificates = []tls.Certificate{*cert}
		}
		if res, err := workspaceClient(t, cfg).Get(workspaceURL(a.URL, workspaceEntriesEndpoint, "pod-a", "")); err == nil {
			res.Body.Close()
			t.Fatal("workspace accepted a client without a valid Central leaf")
		}
	}

	get := func(client *http.Client, address string, want int) (http.Header, string) {
		t.Helper()
		res, err := client.Get(address)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s: status=%d, want %d, body=%q, err=%v", address, res.StatusCode, want, body[:min(200, len(body))], err)
		}
		if want >= 400 && (strings.Contains(string(body), "/workspace") || strings.Contains(string(body), outside)) {
			t.Fatalf("error exposed a path: %q", body)
		}
		return res.Header, string(body)
	}
	fileA := workspaceURL(a.URL, workspaceFileEndpoint, "pod-a", "same file")
	h, body := get(clientA, fileA+"&maxBytes=3", http.StatusOK)
	if body != "a\x00\xff" || h.Get("Content-Length") != "3" || h.Get("Content-Type") != "application/octet-stream" ||
		h.Get("X-AP-Modified-At") != stamp.Format(time.RFC3339Nano) {
		t.Fatalf("file payload or metadata: %q, %v", body, h)
	}
	_, body = get(clientB, workspaceURL(b.URL, workspaceFileEndpoint, "pod-b", "same file"), http.StatusOK)
	if body != "from B" {
		t.Fatalf("same path on B returned %q", body)
	}
	get(clientB, workspaceURL(b.URL, workspaceFileEndpoint, "pod-a", "same file"), http.StatusConflict)
	get(clientA, fileA+"&maxBytes=2", http.StatusRequestEntityTooLarge)
	get(clientA, fileA+"&maxBytes=1048577", http.StatusBadRequest)
	get(clientA, workspaceURL(a.URL, workspaceFileEndpoint, "pod-a", "large"), http.StatusRequestEntityTooLarge)
	get(clientA, workspaceURL(a.URL, workspaceFileEndpoint, "pod-a", "absent"), http.StatusNotFound)
	for _, name := range []string{"", "/etc/passwd", "../project/same file", "z-outside/outside-secret", "outside-file", "local-link", "fifo", "empty"} {
		get(clientA, workspaceURL(a.URL, workspaceFileEndpoint, "pod-a", name), http.StatusBadRequest)
	}
	for _, cwd := range []string{"", "workspace/project", "/workspace-other", "/workspace/project/z-outside"} {
		get(clientA, a.URL+workspaceEntriesEndpoint+"?podUid=pod-a&cwd="+url.QueryEscape(cwd), http.StatusBadRequest)
	}
	get(clientA, workspaceURL(a.URL, workspaceEntriesEndpoint, "", ""), http.StatusBadRequest)
	get(clientA, workspaceURL(a.URL, workspaceEntriesEndpoint, "pod-a", "same file"), http.StatusBadRequest)

	h, body = get(clientA, workspaceURL(a.URL, workspaceEntriesEndpoint, "pod-a", ""), http.StatusOK)
	var listing struct{ Entries []workspaceEntry }
	if err := json.Unmarshal([]byte(body), &listing); err != nil || h.Get("Content-Type") != "application/json" {
		t.Fatalf("directory listing: body=%q headers=%v error=%v", body, h, err)
	}
	var names []string
	for _, entry := range listing.Entries {
		names = append(names, entry.Name)
	}
	if !slices.Equal(names, []string{"crowded", "empty", "large", "same file"}) {
		t.Fatalf("listing order or filtering: %v", names)
	}
	if listing.Entries[0].Kind != "directory" || listing.Entries[0].Size != 0 || listing.Entries[3] != (workspaceEntry{
		Name: "same file", Kind: "file", Size: 3, ModifiedAt: stamp.Format(time.RFC3339Nano),
	}) {
		t.Fatalf("listing metadata: %+v", listing)
	}
	_, body = get(clientA, workspaceURL(a.URL, workspaceEntriesEndpoint, "pod-a", "empty"), http.StatusOK)
	if strings.TrimSpace(body) != `{"entries":[]}` {
		t.Fatalf("empty listing: %q", body)
	}
	limitURL := workspaceURL(a.URL, workspaceEntriesEndpoint, "pod-a", "crowded")
	_, body = get(clientA, limitURL, http.StatusOK)
	if err := json.Unmarshal([]byte(body), &listing); err != nil || len(listing.Entries) != maxWorkspaceEntries {
		t.Fatalf("directory at limit: entries=%d, err=%v", len(listing.Entries), err)
	}
	if err := os.Symlink("0000", filepath.Join(crowded, "overflow-link")); err != nil {
		t.Fatal(err)
	}
	get(clientA, limitURL, http.StatusRequestEntityTooLarge)

	t.Run("directory", func(t *testing.T) {
		check := func(method, uid, cwd, name string, want int, wantCode string) {
			t.Helper()
			q := url.Values{"podUid": {uid}, "cwd": {cwd}}
			if method == http.MethodPost {
				q.Set("name", name)
			}
			req, err := http.NewRequestWithContext(t.Context(), method, a.URL+workspaceDirEndpoint+"?"+q.Encode(), nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := clientA.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != want || (want < 400 && len(body) != 0) {
				t.Fatalf("%s %s: status=%d, want %d, body=%q, err=%v", method, q, res.StatusCode, want, body, err)
			}
			codes := res.Header.Values("X-AP-Directory-Error")
			if (wantCode == "" && len(codes) != 0) || (wantCode != "" && !slices.Equal(codes, []string{wantCode})) {
				t.Fatalf("%s %s: directory error header %q, want %q", method, q, codes, wantCode)
			}
		}
		const cwd, name = "/workspace/project", "new folder"
		check(http.MethodHead, "pod-a", cwd+"/crowded", "", http.StatusNoContent, "")
		check(http.MethodHead, "pod-a", cwd+"/same file", "", http.StatusBadRequest, "")
		check(http.MethodHead, "pod-a", cwd+"/"+name, "", http.StatusNotFound, "")
		check(http.MethodPost, "pod-b", cwd, name, http.StatusConflict, "")
		check(http.MethodPost, "pod-a", cwd, name, http.StatusCreated, "")
		check(http.MethodHead, "pod-a", cwd+"/"+name, "", http.StatusNoContent, "")
		check(http.MethodPost, "pod-a", cwd, name, http.StatusConflict, "already_exists")
		check(http.MethodPost, "pod-a", cwd+"/absent", name, http.StatusNotFound, "")
		check(http.MethodPost, "pod-a", cwd+"/z-outside", "escaped", http.StatusBadRequest, "")
		check(http.MethodPost, "pod-a", cwd, "../escaped", http.StatusBadRequest, "")
		for _, root := range []string{outside, rootA} {
			if _, err := os.Lstat(filepath.Join(root, "escaped")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid directory creation modified the filesystem: %v", err)
			}
		}
	})
}

func TestWorkspaceFileChangesAfterHeaders(t *testing.T) {
	original := bytes.Repeat([]byte("original"), 8192)
	for _, tc := range []struct {
		name   string
		resize func(*os.File) error
		shrink bool
	}{
		{"shrink", func(f *os.File) error { return f.Truncate(0) }, true},
		{"grow", func(f *os.File) error {
			_, err := f.WriteAt([]byte("appended"), int64(len(original)))
			return err
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			project := filepath.Join(root, "project")
			if err := os.Mkdir(project, 0700); err != nil {
				t.Fatal(err)
			}
			file, err := os.Create(filepath.Join(project, "changing"))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if _, err := file.Write(original); err != nil {
				t.Fatal(err)
			}
			b := &bridge{ctx: t.Context(), uid: "fixture-pod", workspace: root, workspaceSlots: make(chan struct{}, maxWorkspaceRequests)}
			proceed := make(chan struct{})
			s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b.serve(workspaceHeaderGate{ResponseWriter: w, proceed: proceed, ctx: r.Context()}, r)
			}))
			serverTLS, central, _, _ := testTLS(t, b.uid)
			s.TLS = serverTLS
			s.StartTLS()
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			addr := workspaceURL(s.URL, workspaceFileEndpoint, b.uid, "changing") + "&maxBytes=" + strconv.Itoa(len(original))
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := workspaceClient(t, central).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK || res.ContentLength != int64(len(original)) {
				t.Fatalf("initial response: status=%d, Content-Length=%d", res.StatusCode, res.ContentLength)
			}
			if err := tc.resize(file); err != nil {
				t.Fatal(err)
			}
			close(proceed)
			body, err := io.ReadAll(res.Body)
			if tc.shrink {
				if !errors.Is(err, io.ErrUnexpectedEOF) || len(body) >= len(original) {
					t.Fatalf("shortened file: bytes=%d, err=%v; want incomplete body", len(body), err)
				}
			} else if err != nil || !bytes.Equal(body, original) {
				t.Fatalf("growing file: bytes=%d, err=%v; want exactly the checked prefix", len(body), err)
			}
		})
	}
}

type workspaceHeaderGate struct {
	http.ResponseWriter
	proceed <-chan struct{}
	ctx     context.Context
}

func (w workspaceHeaderGate) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w workspaceHeaderGate) FlushError() error {
	if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil {
		return err
	}
	select {
	case <-w.proceed:
		return nil
	case <-w.ctx.Done():
		return w.ctx.Err()
	}
}

func TestWorkspaceReadCancellation(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	large, err := os.Create(filepath.Join(project, "bounded"))
	if err != nil {
		t.Fatal(err)
	}
	err = large.Truncate(maxWorkspaceFileBytes)
	large.Close()
	if err != nil {
		t.Fatal(err)
	}
	ctx, shutdown := context.WithCancel(t.Context())
	defer shutdown()
	b := &bridge{
		ctx: ctx, uid: "fixture-pod", workspace: root,
		workspaceSlots: make(chan struct{}, maxWorkspaceRequests), slots: make(chan struct{}, maxConnections),
	}
	for range maxConnections {
		b.slots <- struct{}{}
	}
	finished := make(chan struct{}, maxWorkspaceRequests)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == workspaceFileEndpoint {
			defer func() { finished <- struct{}{} }()
		}
		b.serve(w, r)
	}))
	s.Listener = smallSendBufferListener{s.Listener}
	serverTLS, central, _, _ := testTLS(t, b.uid)
	s.TLS = serverTLS
	s.StartTLS()
	defer s.Close()
	client := workspaceClient(t, central)
	addr := workspaceURL(s.URL, workspaceFileEndpoint, b.uid, "bounded")
	start := func() (context.CancelFunc, *http.Response) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { res.Body.Close() })
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Length") != strconv.Itoa(maxWorkspaceFileBytes) {
			t.Fatalf("opening bounded file: status=%d, headers=%v", res.StatusCode, res.Header)
		}
		return cancel, res
	}
	entries := func(want int) {
		t.Helper()
		res, err := client.Get(workspaceURL(s.URL, workspaceEntriesEndpoint, b.uid, ""))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("entries: status=%d, want %d", res.StatusCode, want)
		}
	}
	waitFinished := func() {
		t.Helper()
		select {
		case <-finished:
		case <-time.After(2 * time.Second):
			t.Fatal("blocked workspace response did not release its slot promptly")
		}
	}
	cancel, first := start()
	defer first.Body.Close()
	_, second := start()
	defer second.Body.Close()
	entries(http.StatusServiceUnavailable)
	cancel()
	waitFinished()
	entries(http.StatusOK)
	shutdown()
	waitFinished()
	if n, err := io.Copy(io.Discard, second.Body); err == nil || n >= maxWorkspaceFileBytes {
		t.Fatalf("shutdown response: bytes=%d, err=%v; want incomplete body", n, err)
	}
	entries(http.StatusServiceUnavailable)
}

func workspaceURL(base, endpoint, uid, name string) string {
	return base + endpoint + "?" + (url.Values{"podUid": {uid}, "cwd": {"/workspace/project"}, "path": {name}}).Encode()
}

func workspaceClient(t *testing.T, cfg *tls.Config) *http.Client {
	t.Helper()
	transport := &http.Transport{TLSClientConfig: cfg}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 4 * time.Second}
}

type smallSendBufferListener struct{ net.Listener }

func (l smallSendBufferListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if err := conn.(*net.TCPConn).SetWriteBuffer(4096); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}
