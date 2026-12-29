package sandboxdaemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

func TestStreamFileCanceledBeforeHashCompletes(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.WriteFile("answer", []byte("result"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := httptest.NewRecorder()
	op := streamFile(ctx, w, w, root, "answer", 1024)
	if op == nil || op.status != http.StatusConflict || op.code != daemonv1.ErrCodeStopping || w.Body.Len() != 0 {
		t.Fatalf("canceled download: error=%+v bytes=%d", op, w.Body.Len())
	}
}

type tarItem struct {
	Name     string
	Typeflag byte
	Mode     int64
	Body     string
	Linkname string
}

func buildTarGz(t *testing.T, items []tarItem) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, it := range items {
		tf := it.Typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		mode := it.Mode
		if mode == 0 {
			if tf == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     it.Name,
			Typeflag: tf,
			Mode:     mode,
			Size:     int64(len(it.Body)),
			Linkname: it.Linkname,
			ModTime:  time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
		}
		if tf != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if tf == tar.TypeReg && len(it.Body) > 0 {
			if _, err := tw.Write([]byte(it.Body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func startTestServerWithLimits(t *testing.T, pki *testPKI, sandboxID, podUID string, clock func() time.Time, limits *StreamLimits) (*Server, *StateMachine, Layout, string) {
	t.Helper()
	workRoot := filepath.Join(t.TempDir(), "work")
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(workRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	layout := NewLayout(workRoot, stateDir)
	if err := layout.CheckStartup(); err != nil {
		t.Fatalf("CheckStartup: %v", err)
	}
	now := clock()
	sm, err := NewStateMachine(StateConfig{
		SandboxID:   sandboxID,
		PodUID:      podUID,
		WorkRoot:    workRoot,
		DeadlineAt:  now.Add(30 * time.Minute),
		IdleTimeout: 30 * time.Second,
		Now:         clock,
	})
	if err != nil {
		t.Fatalf("NewStateMachine: %v", err)
	}
	tlsDir := writeInstanceTLS(t, pki, sandboxID)
	srv, err := NewServer(ServerConfig{
		ListenAddr: "127.0.0.1:0",
		TLSDir:     tlsDir,
		State:      sm,
		Layout:     layout,
		Limits:     limits,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsLn := tls.NewListener(rawLn, srv.HTTPServer().TLSConfig)
	go func() { _ = srv.HTTPServer().Serve(tlsLn) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.HTTPServer().Shutdown(ctx)
	})
	return srv, sm, layout, rawLn.Addr().String()
}

func TestDaemonDirectoryAndFileUploadAtomicReplayAndConflict(t *testing.T) {
	const (
		sandboxID = "11111111-1111-4111-8111-111111111111"
		podUID    = "22222222-2222-4222-8222-222222222222"
	)
	pki := newTestPKI(t)
	now := time.Now().UTC().Truncate(time.Second)
	_, _, layout, addr := startTestServer(t, pki, sandboxID, podUID, func() time.Time { return now })
	client := newTestClient(t, pki, sandboxID, pki.cpClientCert)
	deadlineStr := daemonv1.FormatTimestamp(now.Add(5 * time.Minute))

	baseHdrs := func(mode, target, sha, ct string) map[string]string {
		return map[string]string{
			daemonv1.HeaderProtocol:       daemonv1.ProtocolVersion,
			daemonv1.HeaderSandboxID:      sandboxID,
			daemonv1.HeaderPodUID:         podUID,
			daemonv1.HeaderUploadMode:     mode,
			daemonv1.HeaderUploadTarget:   target,
			daemonv1.HeaderContentSHA256:  sha,
			daemonv1.HeaderUploadDeadline: deadlineStr,
			"Content-Type":                ct,
		}
	}

	items := []tarItem{
		{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "sub/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "sub/app.txt", Typeflag: tar.TypeReg, Mode: 0o644, Body: "v1-content"},
		{Name: "run.sh", Typeflag: tar.TypeReg, Mode: 0o755, Body: "#!/bin/sh\necho hi\n"},
		{Name: "sub/hard.txt", Typeflag: tar.TypeLink, Linkname: "./sub/app.txt"},
	}
	if runtime.GOOS != "windows" {
		items = append(items, tarItem{Name: "sub/latest", Typeflag: tar.TypeSymlink, Linkname: "app.txt"})
	}
	archive, archiveSHA := buildTarGz(t, items)

	// 1. First directory upload to /work/workspace -> 201 Created.
	resp, data := doReq(t, client, http.MethodPost, addr, daemonv1.UploadPath("up-ws-1"),
		baseHdrs(daemonv1.UploadModeDirectory, "/work/workspace/", archiveSHA, daemonv1.ContentTypeGzip), string(archive))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first upload status=%d body=%s", resp.StatusCode, data)
	}
	var receipt daemonv1.UploadState
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Status != daemonv1.UploadStatusCommitted || receipt.Target != "/work/workspace" || receipt.EntryCount != len(items)-1 {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}
	// Verify file contents and permissions.
	gotApp, err := os.ReadFile(filepath.Join(layout.Workspace, "sub", "app.txt"))
	if err != nil || string(gotApp) != "v1-content" {
		t.Fatalf("workspace file mismatch: %q err=%v", gotApp, err)
	}
	gotHard, err := os.ReadFile(filepath.Join(layout.Workspace, "sub", "hard.txt"))
	if err != nil || string(gotHard) != "v1-content" {
		t.Fatalf("hardlink file mismatch: %q err=%v", gotHard, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(layout.Workspace, "run.sh"))
		if err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("expected run.sh perm 0755, got %v err=%v", info.Mode().Perm(), err)
		}
		lt, err := os.Readlink(filepath.Join(layout.Workspace, "sub", "latest"))
		if err != nil || lt != "app.txt" {
			t.Fatalf("expected relative symlink target app.txt, got %q err=%v", lt, err)
		}
	}

	// 2. New key to existing /work/workspace -> 409 UPLOAD_TARGET_EXISTS (never merges).
	resp, data = doReq(t, client, http.MethodPost, addr, daemonv1.UploadPath("up-ws-2"),
		baseHdrs(daemonv1.UploadModeDirectory, "/work/workspace", archiveSHA, daemonv1.ContentTypeGzip), string(archive))
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(data), daemonv1.ErrCodeUploadTargetExists) {
		t.Fatalf("expected 409 UPLOAD_TARGET_EXISTS, got %d %s", resp.StatusCode, data)
	}

	// 3. Modify published file on disk; same-key GET and POST replay return original 200 receipt without overwriting!
	if err := os.WriteFile(filepath.Join(layout.Workspace, "sub", "app.txt"), []byte("modified-by-workload"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, data = doReq(t, client, http.MethodGet, addr, daemonv1.UploadPath("up-ws-1"), map[string]string{
		daemonv1.HeaderProtocol:  daemonv1.ProtocolVersion,
		daemonv1.HeaderSandboxID: sandboxID,
		daemonv1.HeaderPodUID:    podUID,
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET upload status=%d body=%s", resp.StatusCode, data)
	}
	resp, data = doReq(t, client, http.MethodPost, addr, daemonv1.UploadPath("up-ws-1"),
		baseHdrs(daemonv1.UploadModeDirectory, "/work/workspace", archiveSHA, daemonv1.ContentTypeGzip), string(archive))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("replay POST upload status=%d body=%s", resp.StatusCode, data)
	}
	afterReplay, _ := os.ReadFile(filepath.Join(layout.Workspace, "sub", "app.txt"))
	if string(afterReplay) != "modified-by-workload" {
		t.Fatalf("replay overwrote modified workspace file: %q", afterReplay)
	}

	// 4. Same key with different target -> 409 UPLOAD_CONFLICT.
	resp, data = doReq(t, client, http.MethodPost, addr, daemonv1.UploadPath("up-ws-1"),
		baseHdrs(daemonv1.UploadModeDirectory, "/work/inputs/other", archiveSHA, daemonv1.ContentTypeGzip), string(archive))
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(data), daemonv1.ErrCodeUploadConflict) {
		t.Fatalf("expected 409 UPLOAD_CONFLICT, got %d %s", resp.StatusCode, data)
	}

	// 5. Single-file atomic replacement preserves executable permission and leaves no temp file.
	newScript := []byte("#!/bin/sh\necho v2\n")
	resp, data = doReq(t, client, http.MethodPost, addr, daemonv1.UploadPath("up-file-1"),
		baseHdrs(daemonv1.UploadModeFile, "/work/workspace/run.sh", sha256Hex(newScript), daemonv1.ContentTypeOctetStream), string(newScript))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("file upload status=%d body=%s", resp.StatusCode, data)
	}
	gotScript, _ := os.ReadFile(filepath.Join(layout.Workspace, "run.sh"))
	if string(gotScript) != string(newScript) {
		t.Fatalf("file replace content mismatch: %q", gotScript)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(filepath.Join(layout.Workspace, "run.sh"))
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("expected preserved executable perm 0755, got %v", info.Mode().Perm())
		}
	}
	// File upload targeting an existing directory -> 409 UPLOAD_TARGET_EXISTS.
	resp, data = doReq(t, client, http.MethodPost, addr, daemonv1.UploadPath("up-file-dir"),
		baseHdrs(daemonv1.UploadModeFile, "/work/workspace/sub", sha256Hex(newScript), daemonv1.ContentTypeOctetStream), string(newScript))
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(data), daemonv1.ErrCodeUploadTargetExists) {
		t.Fatalf("expected 409 UPLOAD_TARGET_EXISTS for file over dir, got %d %s", resp.StatusCode, data)
	}

	// Staging directory must be completely clean.
	stagingEntries, err := os.ReadDir(layout.Staging)
	if err != nil || len(stagingEntries) != 0 {
		t.Fatalf("expected empty .staging, got %d entries err=%v", len(stagingEntries), err)
	}
}

func TestDaemonUploadSecurityRejectionsAndZeroStagingLeftovers(t *testing.T) {
	const (
		sandboxID = "11111111-1111-4111-8111-111111111111"
		podUID    = "22222222-2222-4222-8222-222222222222"
	)
	pki := newTestPKI(t)
	now := time.Now().UTC().Truncate(time.Second)
	limits := &StreamLimits{
		UploadDirCompressedMaxBytes:   2048,
		UploadDirUncompressedMaxBytes: 4096,
		UploadFileMaxBytes:            2048,
		UploadMaxEntries:              5,
	}
	_, _, layout, addr := startTestServerWithLimits(t, pki, sandboxID, podUID, func() time.Time { return now }, limits)
	client := newTestClient(t, pki, sandboxID, pki.cpClientCert)
	deadlineStr := daemonv1.FormatTimestamp(now.Add(5 * time.Minute))

	uploadRaw := func(key, mode, target, sha, ct string, raw []byte) (*http.Response, []byte) {
		return doReq(t, client, http.MethodPost, addr, daemonv1.UploadPath(key), map[string]string{
			daemonv1.HeaderProtocol:       daemonv1.ProtocolVersion,
			daemonv1.HeaderSandboxID:      sandboxID,
			daemonv1.HeaderPodUID:         podUID,
			daemonv1.HeaderUploadMode:     mode,
			daemonv1.HeaderUploadTarget:   target,
			daemonv1.HeaderContentSHA256:  sha,
			daemonv1.HeaderUploadDeadline: deadlineStr,
			"Content-Type":                ct,
		}, string(raw))
	}

	// 1. Escaping relative symlink -> 422 SYMLINK_ESCAPES_ROOT.
	escSym, escSymSHA := buildTarGz(t, []tarItem{
		{Name: "sub/escape", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"},
	})
	resp, data := uploadRaw("k-sym", daemonv1.UploadModeDirectory, "/work/workspace", escSymSHA, daemonv1.ContentTypeGzip, escSym)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(data), daemonv1.ErrCodeSymlinkEscapesRoot) {
		t.Fatalf("expected 422 SYMLINK_ESCAPES_ROOT, got %d %s", resp.StatusCode, data)
	}

	// 2. Hardlink targeting non-existent or external path -> 422.
	badHard, badHardSHA := buildTarGz(t, []tarItem{
		{Name: "hl", Typeflag: tar.TypeLink, Linkname: "missing.txt"},
	})
	resp, data = uploadRaw("k-hard", daemonv1.UploadModeDirectory, "/work/workspace", badHardSHA, daemonv1.ContentTypeGzip, badHard)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for bad hardlink, got %d %s", resp.StatusCode, data)
	}

	// 3. FIFO special file -> 422 UNSUPPORTED_FILE_TYPE.
	fifoArchive, fifoSHA := buildTarGz(t, []tarItem{
		{Name: "pipe", Typeflag: tar.TypeFifo, Mode: 0o600},
	})
	resp, data = uploadRaw("k-fifo", daemonv1.UploadModeDirectory, "/work/workspace", fifoSHA, daemonv1.ContentTypeGzip, fifoArchive)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(data), daemonv1.ErrCodeUnsupportedFileType) {
		t.Fatalf("expected 422 UNSUPPORTED_FILE_TYPE, got %d %s", resp.StatusCode, data)
	}

	// 4. Member traversing earlier symlink -> 422 ARCHIVE_INVALID.
	if runtime.GOOS != "windows" {
		symTrav, symTravSHA := buildTarGz(t, []tarItem{
			{Name: "dir", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "dir"},
			{Name: "link/pwn.txt", Typeflag: tar.TypeReg, Body: "bad"},
		})
		resp, data = uploadRaw("k-symtrav", daemonv1.UploadModeDirectory, "/work/workspace", symTravSHA, daemonv1.ContentTypeGzip, symTrav)
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(data), daemonv1.ErrCodeArchiveInvalid) {
			t.Fatalf("expected 422 ARCHIVE_INVALID for symlink traversal, got %d %s", resp.StatusCode, data)
		}
	}

	// 5. Wrong SHA-256 -> 422 DIGEST_MISMATCH.
	goodArchive, _ := buildTarGz(t, []tarItem{{Name: "a.txt", Body: "ok"}})
	resp, data = uploadRaw("k-sha", daemonv1.UploadModeDirectory, "/work/workspace", strings.Repeat("a", 64), daemonv1.ContentTypeGzip, goodArchive)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(data), daemonv1.ErrCodeDigestMismatch) {
		t.Fatalf("expected 422 DIGEST_MISMATCH, got %d %s", resp.StatusCode, data)
	}

	// 6. Trailing garbage after gzip stream -> 422 ARCHIVE_INVALID.
	withGarbage := append(append([]byte(nil), goodArchive...), []byte("TRAILING-JUNK")...)
	resp, data = uploadRaw("k-junk", daemonv1.UploadModeDirectory, "/work/workspace", sha256Hex(withGarbage), daemonv1.ContentTypeGzip, withGarbage)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(data), daemonv1.ErrCodeArchiveInvalid) {
		t.Fatalf("expected 422 ARCHIVE_INVALID for trailing garbage, got %d %s", resp.StatusCode, data)
	}

	// 7. Truncated archive -> 422 ARCHIVE_INVALID.
	trunc := goodArchive[:len(goodArchive)/2]
	resp, data = uploadRaw("k-trunc", daemonv1.UploadModeDirectory, "/work/workspace", sha256Hex(trunc), daemonv1.ContentTypeGzip, trunc)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(data), daemonv1.ErrCodeArchiveInvalid) {
		t.Fatalf("expected 422 ARCHIVE_INVALID for truncated stream, got %d %s", resp.StatusCode, data)
	}

	// 8. Entry count over limit (6 > 5) -> 413 PAYLOAD_TOO_LARGE.
	tooMany := make([]tarItem, 6)
	for i := range tooMany {
		tooMany[i] = tarItem{Name: fmt.Sprintf("f%d.txt", i), Body: "x"}
	}
	tooManyRaw, tooManySHA := buildTarGz(t, tooMany)
	resp, data = uploadRaw("k-entries", daemonv1.UploadModeDirectory, "/work/workspace", tooManySHA, daemonv1.ContentTypeGzip, tooManyRaw)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(data), daemonv1.ErrCodePayloadTooLarge) {
		t.Fatalf("expected 413 PAYLOAD_TOO_LARGE for entries, got %d %s", resp.StatusCode, data)
	}

	// 9. Uncompressed over limit (>4096 bytes) -> 413 PAYLOAD_TOO_LARGE.
	bigUncomp, bigUncompSHA := buildTarGz(t, []tarItem{
		{Name: "big1.txt", Body: strings.Repeat("a", 2000)},
		{Name: "big2.txt", Body: strings.Repeat("b", 2000)},
		{Name: "big3.txt", Body: strings.Repeat("c", 500)},
	})
	resp, data = uploadRaw("k-uncomp", daemonv1.UploadModeDirectory, "/work/workspace", bigUncompSHA, daemonv1.ContentTypeGzip, bigUncomp)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(data), daemonv1.ErrCodePayloadTooLarge) {
		t.Fatalf("expected 413 PAYLOAD_TOO_LARGE for uncompressed size, got %d %s", resp.StatusCode, data)
	}

	// 10. Component-by-component symlink escape (intermediate symlink expanded BEFORE ".."):
	// a/b/c/link -> ../../.. resolves to archive root "", so a/b/c/link/.. escapes root!
	// Lexical cleaning before expanding intermediate links would wrongly accept it as a/b/c.
	if runtime.GOOS != "windows" {
		symDotDot, symDotDotSHA := buildTarGz(t, []tarItem{
			{Name: "a/b/c/link", Typeflag: tar.TypeSymlink, Linkname: "../../.."},
			{Name: "escape", Typeflag: tar.TypeSymlink, Linkname: "a/b/c/link/.."},
		})
		resp, data = uploadRaw("k-sym-dotdot", daemonv1.UploadModeDirectory, "/work/workspace", symDotDotSHA, daemonv1.ContentTypeGzip, symDotDot)
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(data), daemonv1.ErrCodeSymlinkEscapesRoot) {
			t.Fatalf("expected 422 SYMLINK_ESCAPES_ROOT for intermediate symlink + .., got %d %s", resp.StatusCode, data)
		}
	}

	// 11. Implicit parent directory bomb: only 2 tar entries, but 6 implicit parent dirs + 2 files = 8 > max 5!
	implicitBomb, implicitBombSHA := buildTarGz(t, []tarItem{
		{Name: "d1/d2/d3/a.txt", Body: "x"},
		{Name: "e1/e2/e3/b.txt", Body: "y"},
	})
	resp, data = uploadRaw("k-implicit-bomb", daemonv1.UploadModeDirectory, "/work/workspace", implicitBombSHA, daemonv1.ContentTypeGzip, implicitBomb)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(data), daemonv1.ErrCodePayloadTooLarge) {
		t.Fatalf("expected 413 PAYLOAD_TOO_LARGE for implicit parent dir object count bomb, got %d %s", resp.StatusCode, data)
	}

	// 12. Workspace must still NOT exist and .staging must be completely clean!
	if _, err := os.Lstat(layout.Workspace); !os.IsNotExist(err) {
		t.Fatalf("expected /work/workspace to remain absent after failed uploads, err=%v", err)
	}
	if stagingEntries, err := os.ReadDir(layout.Staging); err != nil || len(stagingEntries) != 0 {
		t.Fatalf("expected clean .staging after failures, got %d entries err=%v", len(stagingEntries), err)
	}
}

func TestDaemonFenceAbsentVsLateUploadAndIdleRace(t *testing.T) {
	const (
		sandboxID = "11111111-1111-4111-8111-111111111111"
		podUID    = "22222222-2222-4222-8222-222222222222"
	)
	pki := newTestPKI(t)
	var mu sync.Mutex
	cur := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	limits := &StreamLimits{UploadIdleTimeout: 300 * time.Millisecond}
	_, _, _, addr := startTestServerWithLimits(t, pki, sandboxID, podUID, clock, limits)
	client := newTestClient(t, pki, sandboxID, pki.cpClientCert)
	hdrs := map[string]string{
		daemonv1.HeaderProtocol:  daemonv1.ProtocolVersion,
		daemonv1.HeaderSandboxID: sandboxID,
		daemonv1.HeaderPodUID:    podUID,
	}

	// 1. GET unknown upload key returns exact 404 UPLOAD_NOT_FOUND (distinct from generic NOT_FOUND).
	resp, data := doReq(t, client, http.MethodGet, addr, daemonv1.UploadPath("up-absent"), hdrs, "")
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(data), daemonv1.ErrCodeUploadNotFound) {
		t.Fatalf("expected 404 UPLOAD_NOT_FOUND, got %d %s", resp.StatusCode, data)
	}

	// 2. fence-absent seals key; late POST returns 409 UPLOAD_FENCED.
	resp, data = doReq(t, client, http.MethodPost, addr, daemonv1.UploadFenceAbsentPath("up-absent"), hdrs, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fence-absent status=%d body=%s", resp.StatusCode, data)
	}
	var fenceResp daemonv1.UploadFenceAbsentResponse
	if err := json.Unmarshal(data, &fenceResp); err != nil || fenceResp.Existed || !fenceResp.Fenced || fenceResp.Upload != nil {
		t.Fatalf("unexpected fence-absent response: %+v err=%v", fenceResp, err)
	}
	raw, sha := buildTarGz(t, []tarItem{{Name: "a.txt", Body: "late"}})
	uploadHdrs := map[string]string{
		daemonv1.HeaderProtocol:       daemonv1.ProtocolVersion,
		daemonv1.HeaderSandboxID:      sandboxID,
		daemonv1.HeaderPodUID:         podUID,
		daemonv1.HeaderUploadMode:     daemonv1.UploadModeDirectory,
		daemonv1.HeaderUploadTarget:   "/work/workspace",
		daemonv1.HeaderContentSHA256:  sha,
		daemonv1.HeaderUploadDeadline: daemonv1.FormatTimestamp(cur.Add(5 * time.Minute)),
		"Content-Type":                daemonv1.ContentTypeGzip,
	}
	resp, data = doReq(t, client, http.MethodPost, addr, daemonv1.UploadPath("up-absent"), uploadHdrs, string(raw))
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(data), daemonv1.ErrCodeUploadFenced) {
		t.Fatalf("expected 409 UPLOAD_FENCED for late upload, got %d %s", resp.StatusCode, data)
	}

	// 3. Stalled upload while past idleTimeout:
	//    - idle-fence gets 409 BUSY (never kills active upload)
	//    - GET /v1/status stays fast & responsive
	//    - idle read timeout aborts stalled upload as 408 UPLOAD_DEADLINE_EXCEEDED and releases slot.
	pr, pw := io.Pipe()
	defer pw.Close()
	req, _ := http.NewRequest(http.MethodPost, "https://"+addr+daemonv1.UploadPath("up-slow"), pr)
	for k, v := range uploadHdrs {
		req.Header.Set(k, v)
	}
	doneCh := make(chan int, 1)
	go func() {
		r, err := client.Do(req)
		if err != nil {
			doneCh <- -1
			return
		}
		_, _ = io.ReadAll(r.Body)
		r.Body.Close()
		doneCh <- r.StatusCode
	}()

	// Write a tiny chunk so daemon enters receiving & holds activeOp.
	_, _ = pw.Write(raw[:4])
	time.Sleep(40 * time.Millisecond)

	// Advance clock past idleTimeout (30s) while upload holds slot.
	mu.Lock()
	cur = cur.Add(60 * time.Second)
	mu.Unlock()

	// Control RPC /v1/status must not be blocked and shows activeOp=upload.
	stResp, stData := doReq(t, client, http.MethodGet, addr, daemonv1.PathStatus, hdrs, "")
	if stResp.StatusCode != http.StatusOK || !strings.Contains(string(stData), `"kind":"upload"`) {
		t.Fatalf("expected active upload in status, got %d %s", stResp.StatusCode, stData)
	}
	// idle-fence must lose to active upload with 409 BUSY.
	ifResp, ifData := doReq(t, client, http.MethodPost, addr, daemonv1.PathIdleFence, hdrs, "")
	if ifResp.StatusCode != http.StatusConflict || !strings.Contains(string(ifData), daemonv1.ErrCodeBusy) {
		t.Fatalf("expected 409 BUSY on idle-fence during upload, got %d %s", ifResp.StatusCode, ifData)
	}

	// Wait for 300ms idle read timeout to abort the stalled upload cleanly.
	select {
	case code := <-doneCh:
		if code != http.StatusRequestTimeout {
			t.Fatalf("expected 408 on stalled upload idle timeout, got %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stalled upload did not time out on idle deadline")
	}

	// Active slot must be released immediately.
	stResp, stData = doReq(t, client, http.MethodGet, addr, daemonv1.PathStatus, hdrs, "")
	if stResp.StatusCode != http.StatusOK || !strings.Contains(string(stData), `"activeOp":null`) {
		t.Fatalf("expected released activeOp after timeout, got %d %s", stResp.StatusCode, stData)
	}
}

func verifyExportParts(t *testing.T, resp *http.Response, body []byte) ([]byte, daemonv1.ExportManifest) {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/mixed" || params["boundary"] == "" {
		t.Fatalf("invalid export Content-Type: %q err=%v", resp.Header.Get("Content-Type"), err)
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	readPart := func() []byte {
		t.Helper()
		p, err := mr.NextPart()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(p)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	archive := readPart()
	var manifest daemonv1.ExportManifest
	if err := json.Unmarshal(readPart(), &manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := mr.NextPart(); err != io.EOF {
		t.Fatalf("expected closing boundary after manifest, got %v", err)
	}
	if !manifest.Complete || manifest.ArchiveSHA256 != sha256Hex(archive) || manifest.ArchiveBytes != int64(len(archive)) || manifest.EntryCount != len(manifest.Entries) {
		t.Fatalf("manifest integrity mismatch: %+v", manifest)
	}
	return archive, manifest
}

func TestDaemonExportPruningDedupSortingAndManifestVerification(t *testing.T) {
	const (
		sandboxID = "11111111-1111-4111-8111-111111111111"
		podUID    = "22222222-2222-4222-8222-222222222222"
	)
	pki := newTestPKI(t)
	now := time.Now().UTC().Truncate(time.Second)
	_, _, layout, addr := startTestServer(t, pki, sandboxID, podUID, func() time.Time { return now })
	client := newTestClient(t, pki, sandboxID, pki.cpClientCert)
	hdrs := map[string]string{
		daemonv1.HeaderProtocol:  daemonv1.ProtocolVersion,
		daemonv1.HeaderSandboxID: sandboxID,
		daemonv1.HeaderPodUID:    podUID,
		"Content-Type":           "application/json",
	}

	// Populate /work/workspace and /work/outputs.
	if err := os.MkdirAll(filepath.Join(layout.Workspace, "out", "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(layout.Workspace, "out", "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.Workspace, "out", "result.txt"), []byte("hello-export"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.Workspace, "out", "node_modules", "pkg", "skip.js"), []byte("skip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.Workspace, "out", "tmp", "drop.txt"), []byte("drop"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.Outputs, "summary.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink("result.txt", filepath.Join(layout.Workspace, "out", "latest")); err != nil {
			t.Fatal(err)
		}
	}

	if runtime.GOOS != "windows" {
		link := filepath.Join(layout.Workspace, "link")
		if err := os.Symlink("out", link); err != nil {
			t.Fatal(err)
		}
		resp, _ := doReq(t, client, http.MethodGet, addr, daemonv1.PathFiles+"?path=workspace/link/result.txt", hdrs, "")
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("followed intermediate symlink: %s", resp.Status)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Missing path -> 404 PATH_NOT_FOUND.
	resp, data := doReq(t, client, http.MethodPost, addr, daemonv1.PathExports, hdrs, `{"paths":["workspace/no-such-file"],"format":"tar+gzip"}`)
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(data), daemonv1.ErrCodePathNotFound) {
		t.Fatalf("expected 404 PATH_NOT_FOUND, got %d %s", resp.StatusCode, data)
	}

	// 2. 65 paths and 33 excludes -> 400 INVALID_ARGUMENT; 64 paths / 32 excludes syntax accepted.
	paths65 := make([]string, 65)
	for i := range paths65 {
		paths65[i] = "workspace/out"
	}
	raw65, _ := json.Marshal(map[string]any{"paths": paths65, "format": "tar+gzip"})
	resp, _ = doReq(t, client, http.MethodPost, addr, daemonv1.PathExports, hdrs, string(raw65))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for 65 paths, got %d", resp.StatusCode)
	}
	ex33 := make([]string, 33)
	for i := range ex33 {
		ex33[i] = fmt.Sprintf("ex%d", i)
	}
	raw33, _ := json.Marshal(map[string]any{"paths": []string{"workspace/out"}, "exclude": ex33, "format": "tar+gzip"})
	resp, _ = doReq(t, client, http.MethodPost, addr, daemonv1.PathExports, hdrs, string(raw33))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for 33 excludes, got %d", resp.StatusCode)
	}

	// 3. Valid export with overlapping paths + component & prefix excludes.
	expBody := `{"paths":["workspace/out","workspace/out/result.txt","outputs/summary.json"],"exclude":["node_modules","workspace/out/tmp"],"format":"tar+gzip"}`
	resp, body := doReq(t, client, http.MethodPost, addr, daemonv1.PathExports, hdrs, expBody)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status=%d body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get(daemonv1.HeaderExportFormat) != daemonv1.ExportHeaderFormatV1 || resp.Header.Get(daemonv1.HeaderSource) != daemonv1.SourceSandbox {
		t.Fatalf("missing export headers: %+v", resp.Header)
	}
	archiveBytes, manifest := verifyExportParts(t, resp, body)

	// Verify UTF-8 sort order, exclude pruning, deduplication, and 1-to-1 tar match.
	gzr, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		t.Fatalf("gzip open: %v", err)
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	var tarPaths []string
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar read: %v", err)
		}
		if strings.Contains(hdr.Name, "node_modules") || strings.Contains(hdr.Name, "/tmp") {
			t.Fatalf("excluded entry leaked into export: %s", hdr.Name)
		}
		tarPaths = append(tarPaths, hdr.Name)
	}
	if len(tarPaths) != len(manifest.Entries) {
		t.Fatalf("tar entry count %d != manifest count %d", len(tarPaths), len(manifest.Entries))
	}
	for i, e := range manifest.Entries {
		if tarPaths[i] != e.Path {
			t.Fatalf("entry %d tar path %q != manifest path %q", i, tarPaths[i], e.Path)
		}
		if i > 0 && manifest.Entries[i-1].Path >= e.Path {
			t.Fatalf("entries not strictly UTF-8 sorted: %q >= %q", manifest.Entries[i-1].Path, e.Path)
		}
	}

	// 4. Exported symlink bouncing through an EXCLUDED/pruned symlink to escape root MUST be rejected!
	if runtime.GOOS != "windows" {
		if err := os.Symlink("../../../etc/passwd", filepath.Join(layout.Workspace, "out", "node_modules", "bad")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("node_modules/bad", filepath.Join(layout.Workspace, "out", "bounce")); err != nil {
			t.Fatal(err)
		}
		resp, data = doReq(t, client, http.MethodPost, addr, daemonv1.PathExports, hdrs, expBody)
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(data), daemonv1.ErrCodeSymlinkEscapesRoot) {
			t.Fatalf("expected 422 SYMLINK_ESCAPES_ROOT for symlink bouncing through pruned dir, got %d %s", resp.StatusCode, data)
		}
	}
}

func TestResolvePathInTreePOSIXComponentOrderAndLoops(t *testing.T) {
	// Direct OS-independent verification of component-by-component symlink expansion BEFORE "..":
	// a/b/c/link -> ../../.. resolves to archive root "", so "a/b/c/link/.." MUST escape root!
	symlinks := map[string]string{
		"a/b/c/link":          "../../..",
		"a/safe":              "../ok.txt",
		"loop1":               "loop2",
		"loop2":               "loop1",
		"out/node_modules/up": "../../../etc/passwd",
		"out/bounce":          "node_modules/up",
	}
	lookup := func(rel string) (string, bool, *daemonOpError) {
		v, ok := symlinks[rel]
		return v, ok, nil
	}

	if _, err := resolvePathInTree(".", "a/b/c/link/..", nil, lookup); err == nil || err.code != daemonv1.ErrCodeSymlinkEscapesRoot {
		t.Fatalf("expected SYMLINK_ESCAPES_ROOT for intermediate symlink followed by .., got %+v", err)
	}
	if _, err := resolvePathInTree(".", "loop1", nil, lookup); err == nil || err.code != daemonv1.ErrCodeSymlinkEscapesRoot {
		t.Fatalf("expected SYMLINK_ESCAPES_ROOT for symlink loop, got %+v", err)
	}
	if _, err := resolvePathInTree("out", "node_modules/up", []string{"out"}, lookup); err == nil || err.code != daemonv1.ErrCodeSymlinkEscapesRoot {
		t.Fatalf("expected SYMLINK_ESCAPES_ROOT for symlink escaping export scope via pruned dir, got %+v", err)
	}
	resolved, err := resolvePathInTree("a", "../ok.txt", nil, lookup)
	if err != nil || resolved != "ok.txt" {
		t.Fatalf("expected valid relative in-tree symlink to resolve to ok.txt, got %q err=%+v", resolved, err)
	}
}

func TestExportOverlappingAncestorAndSymlinkDedupVsStandaloneEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink semantics require non-Windows OS")
	}
	const (
		sandboxID = "55555555-5555-4555-8555-555555555555"
		podUID    = "66666666-6666-4666-8666-666666666666"
	)
	pki := newTestPKI(t)
	now := time.Now().UTC().Truncate(time.Second)
	_, _, layout, addr := startTestServer(t, pki, sandboxID, podUID, func() time.Time { return now })
	client := newTestClient(t, pki, sandboxID, pki.cpClientCert)

	if err := os.MkdirAll(filepath.Join(layout.Workspace, "out", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.Workspace, "out", "ok.txt"), []byte("inside-out"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../ok.txt", filepath.Join(layout.Workspace, "out", "sub", "link")); err != nil {
		t.Fatal(err)
	}

	hdrs := map[string]string{
		daemonv1.HeaderProtocol:  daemonv1.ProtocolVersion,
		daemonv1.HeaderSandboxID: sandboxID,
		daemonv1.HeaderPodUID:    podUID,
		"Content-Type":           "application/json",
	}

	// 1. Overlapping ancestor + descendant symlink: workspace/out validates link->../ok.txt
	//    within workspace/out; workspace/out/sub/link is already in seen and MUST be skipped
	//    (not re-evaluated under the narrower workspace/out/sub scope) and deduplicated once.
	expOverlap := `{"paths":["workspace/out/sub/link","workspace/out"],"format":"tar+gzip"}`
	resp, data := doReq(t, client, http.MethodPost, addr, daemonv1.PathExports, hdrs, expOverlap)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("overlapping ancestor+symlink export expected 200, got %d %s", resp.StatusCode, data)
	}
	_, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || params["boundary"] == "" {
		t.Fatalf("invalid Content-Type %q err=%v", resp.Header.Get("Content-Type"), err)
	}
	mr := multipart.NewReader(bytes.NewReader(data), params["boundary"])
	if _, err := mr.NextPart(); err != nil {
		t.Fatalf("read archive part: %v", err)
	}
	p2, err := mr.NextPart()
	if err != nil {
		t.Fatalf("read manifest part: %v", err)
	}
	var manifest daemonv1.ExportManifest
	if err := json.NewDecoder(p2).Decode(&manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	linkCount := 0
	for _, e := range manifest.Entries {
		if e.Path == "workspace/out/sub/link" {
			linkCount++
			if e.Kind != daemonv1.ExportEntryKindSymlink || e.LinkTarget == nil || *e.LinkTarget != "../ok.txt" {
				t.Fatalf("unexpected symlink manifest entry: %+v", e)
			}
		}
	}
	if linkCount != 1 {
		t.Fatalf("expected workspace/out/sub/link exactly once in manifest, got %d (%+v)", linkCount, manifest.Entries)
	}

	// 2. Standalone narrower path without ancestor MUST still reject link->../ok.txt as escaping scope.
	expStandalone := `{"paths":["workspace/out/sub/link"],"format":"tar+gzip"}`
	resp, data = doReq(t, client, http.MethodPost, addr, daemonv1.PathExports, hdrs, expStandalone)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(data), daemonv1.ErrCodeSymlinkEscapesRoot) {
		t.Fatalf("standalone out-of-scope symlink expected 422 SYMLINK_ESCAPES_ROOT, got %d %s", resp.StatusCode, data)
	}

	// 3. Overlapping ancestor with a truly escaping symlink MUST still be rejected.
	if err := os.Symlink("../../outside.txt", filepath.Join(layout.Workspace, "out", "sub", "escape")); err != nil {
		t.Fatal(err)
	}
	resp, data = doReq(t, client, http.MethodPost, addr, daemonv1.PathExports, hdrs, expOverlap)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(data), daemonv1.ErrCodeSymlinkEscapesRoot) {
		t.Fatalf("truly escaping symlink under ancestor expected 422 SYMLINK_ESCAPES_ROOT, got %d %s", resp.StatusCode, data)
	}
}
