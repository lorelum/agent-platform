package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestBlackBoxImportBoundary enforces #584 independence: cmd/sandbox-smoke must
// not directly or indirectly depend on internal CP, daemon, internal wire,
// Kubernetes client, SQLite, or legacy execution-smoke packages.
func TestBlackBoxImportBoundary(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", "-test", ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps -test failed: %v\n%s", err, string(out))
	}
	forbidden := []string{
		"github.com/lorelum/agent-platform/internal/controlplane",
		"github.com/lorelum/agent-platform/internal/sandboxdaemon",
		"github.com/lorelum/agent-platform/contracts/sandbox/daemon",
		"github.com/lorelum/agent-platform/cmd/execution-smoke",
		"k8s.io/",
		"modernc.org/sqlite",
		"github.com/mattn/go-sqlite3",
	}
	for _, line := range strings.Split(string(out), "\n") {
		pkg := strings.TrimSpace(line)
		if pkg == "" {
			continue
		}
		for _, bad := range forbidden {
			if strings.Contains(pkg, bad) {
				t.Errorf("forbidden dependency detected in cmd/sandbox-smoke closure: %s (matched %s)", pkg, bad)
			}
		}
	}
}

type faultMode int

const (
	faultNone faultMode = iota
	faultLogDropFinalSlice
	faultLogBadSliceSHA
	faultExportTruncatedArchive
	faultExportMissingClosingBoundary
	faultExportMissingManifest
	faultExportIncompleteManifest
	faultExportBadArchiveSHA
	faultExportBadEntrySHA
	faultExportUnsafePath
	faultExportEntryCountMismatch
	faultExportExpired410
)

type recordedReq struct {
	Method string
	Path   string
}

type mockSandboxServer struct {
	mu           sync.Mutex
	fault        faultMode
	requests     []recordedReq
	sandboxID    string
	podUID       string
	createKey    string
	uploadDirKey string
	uploadFileK  string
	exec1Key     string
	exec2Key     string
	exec1ID      string
	exec2ID      string
	execCount    int
	deleteCount  int
	terminated   bool
	fileSHA      string
	marker       string
	server       *httptest.Server
}

func newMockSandboxServer(t *testing.T) *mockSandboxServer {
	t.Helper()
	m := &mockSandboxServer{
		sandboxID: "00000000-0000-4000-8000-000000000001",
		podUID:    "pod-uid-orig-001",
		exec1ID:   "00000000-0000-4000-8000-000000000101",
		exec2ID:   "00000000-0000-4000-8000-000000000102",
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockSandboxServer) setFault(f faultMode) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fault = f
}

func (m *mockSandboxServer) snapshot() (reqs []recordedReq, execs, deletes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reqs = append([]recordedReq(nil), m.requests...)
	return reqs, m.execCount, m.deleteCount
}

func (m *mockSandboxServer) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.requests = append(m.requests, recordedReq{Method: r.Method, Path: r.URL.Path})
	fault := m.fault
	terminated := m.terminated
	m.mu.Unlock()

	if r.Header.Get("Authorization") != "Bearer test-caller-token" {
		writeErrJSON(w, http.StatusUnauthorized, "UNAUTHORIZED", "unauthorized")
		return
	}

	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/sandbox/capabilities":
		writeJSON(w, http.StatusOK, SandboxCapabilities{
			ContractVersion:        "v1",
			CallerID:               "caller-a",
			ModelCapabilityEnabled: false,
			AllowedNetworks:        []string{"none"},
		})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/sandbox/templates/"):
		writeJSON(w, http.StatusOK, SandboxTemplate{
			Name:              "node24-offline",
			Platform:          "linux/amd64",
			ImageDigest:       "index.docker.io/library/node@sha256:" + strings.Repeat("a", 64),
			DaemonImageDigest: "ghcr.io/lorelum/agent-platform/ap-sandbox-daemon@sha256:" + strings.Repeat("b", 64),
			UID:               1000,
			GID:               1000,
			DefaultWorkdir:    "/work/workspace",
			DefaultNetwork:    "none",
			ResourceProfile:   "standard",
			DefaultEnv:        map[string]string{"LANG": "C.UTF-8"},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes":
		var req SandboxCreateRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		m.mu.Lock()
		m.createKey = r.Header.Get("Idempotency-Key")
		if runID, ok := req.Labels["smoke-run"]; ok {
			m.marker = "ap-marker-" + runID
		}
		m.mu.Unlock()
		w.Header().Set("Location", "/v1/sandboxes/"+m.sandboxID)
		writeJSON(w, http.StatusAccepted, m.sandboxView("queued"))
	case r.Method == http.MethodGet && r.URL.Path == "/v1/sandboxes/"+m.sandboxID:
		st := "ready"
		if terminated {
			st = "terminated"
		}
		writeJSON(w, http.StatusOK, m.sandboxView(st))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/sandbox/create-keys/"):
		st := "ready"
		if terminated {
			st = "terminated"
		}
		writeJSON(w, http.StatusOK, SandboxCreateKeyLookup{
			CreateKey:          m.createKey,
			RequestFingerprint: "sha256:" + strings.Repeat("c", 64),
			Sandbox:            m.sandboxView(st),
		})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/"+m.sandboxID+"/uploads":
		body, _ := io.ReadAll(r.Body)
		key := r.Header.Get("Idempotency-Key")
		mode := r.Header.Get("X-AP-Upload-Mode")
		target := r.Header.Get("X-AP-Upload-Target")
		sha := r.Header.Get("X-AP-Content-SHA256")
		m.mu.Lock()
		if mode == "directory" {
			m.uploadDirKey = key
		} else {
			m.uploadFileK = key
			m.fileSHA = sha
		}
		m.mu.Unlock()
		src := "sandbox"
		writeJSON(w, http.StatusCreated, SandboxUploadReceipt{
			SandboxID:          m.sandboxID,
			UploadKey:          key,
			RequestFingerprint: "sha256:" + strings.Repeat("d", 64),
			Mode:               mode,
			Target:             target,
			ContentSHA256:      sha,
			Status:             "committed",
			Source:             &src,
			CompressedBytes:    int64(len(body)),
			UncompressedBytes:  int64(len(body)),
			EntryCount:         1,
			ContentAvailable:   !terminated,
		})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/sandboxes/"+m.sandboxID+"/upload-keys/"):
		m.mu.Lock()
		sha := m.fileSHA
		m.mu.Unlock()
		src := "sandbox"
		writeJSON(w, http.StatusOK, SandboxUploadReceipt{
			SandboxID:        m.sandboxID,
			UploadKey:        filepath.Base(r.URL.Path),
			Mode:             "file",
			Target:           "/work/workspace/replaced.txt",
			ContentSHA256:    sha,
			Status:           "committed",
			Source:           &src,
			ContentAvailable: !terminated,
		})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/"+m.sandboxID+"/execs":
		key := r.Header.Get("Idempotency-Key")
		m.mu.Lock()
		m.execCount++
		id := m.exec1ID
		if m.execCount == 1 {
			m.exec1Key = key
		} else {
			id = m.exec2ID
			m.exec2Key = key
		}
		m.mu.Unlock()
		w.Header().Set("Location", "/v1/sandboxes/"+m.sandboxID+"/execs/"+id)
		writeJSON(w, http.StatusAccepted, m.execView(id, key))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/sandboxes/"+m.sandboxID+"/exec-keys/"):
		writeJSON(w, http.StatusOK, m.execView(m.exec1ID, m.exec1Key))
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/logs"):
		if terminated {
			writeErrJSON(w, http.StatusGone, "SANDBOX_CONTENT_UNAVAILABLE", "gone")
			return
		}
		m.handleLogs(w, r, fault)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/sandboxes/"+m.sandboxID+"/exports":
		if terminated || fault == faultExportExpired410 {
			writeErrJSON(w, http.StatusGone, "SANDBOX_CONTENT_UNAVAILABLE", "gone")
			return
		}
		m.handleExport(w, fault)
	case r.Method == http.MethodDelete && r.URL.Path == "/v1/sandboxes/"+m.sandboxID:
		m.mu.Lock()
		m.deleteCount++
		m.terminated = true
		m.mu.Unlock()
		writeJSON(w, http.StatusAccepted, m.sandboxView("terminating"))
	default:
		writeErrJSON(w, http.StatusNotFound, "SANDBOX_NOT_FOUND", "not found")
	}
}

func (m *mockSandboxServer) sandboxView(state string) SandboxView {
	uid := m.podUID
	dl := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	var reason *string
	if state == "terminated" || state == "terminating" {
		r := "deleted_by_caller"
		reason = &r
	}
	return SandboxView{
		ID:                m.sandboxID,
		CreateKey:         m.createKey,
		State:             state,
		TerminationReason: reason,
		Network:           "none",
		ResourceProfile:   "standard",
		PodUID:            &uid,
		DeadlineAt:        &dl,
		ContentAvailable:  state == "ready",
	}
}

func (m *mockSandboxServer) execView(id, key string) SandboxExecView {
	zero := 0
	clean := true
	return SandboxExecView{
		ExecID:           id,
		SandboxID:        m.sandboxID,
		OpKey:            key,
		Status:           "succeeded",
		Source:           "sandbox",
		ExitCode:         &zero,
		ReapClean:        &clean,
		ContentAvailable: true,
	}
}

func (m *mockSandboxServer) handleLogs(w http.ResponseWriter, r *http.Request, fault faultMode) {
	stream := r.URL.Query().Get("stream")
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	m.mu.Lock()
	marker := m.marker
	m.mu.Unlock()

	prefix := "r1"
	if strings.Contains(r.URL.Path, m.exec2ID) {
		prefix = "r2"
	}
	full := []byte(fmt.Sprintf("%s-%s:%s-chunk1-%s-chunk2\n", prefix, stream, marker, marker))
	if fault == faultLogDropFinalSlice && offset == 0 {
		// Return first half with EOF=false, then fail on the second slice.
		half := full[:len(full)/2]
		sum := sha256.Sum256(half)
		w.Header().Set("X-AP-Stream", stream)
		w.Header().Set("X-AP-Offset", "0")
		w.Header().Set("X-AP-Next-Offset", strconv.Itoa(len(half)))
		w.Header().Set("X-AP-Total-Bytes", strconv.Itoa(len(full)))
		w.Header().Set("X-AP-Emitted-Bytes", strconv.Itoa(len(full)))
		w.Header().Set("X-AP-Truncated", "false")
		w.Header().Set("X-AP-EOF", "false")
		w.Header().Set("X-AP-Slice-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("X-AP-Source", "sandbox")
		_, _ = w.Write(half)
		return
	}
	if fault == faultLogDropFinalSlice && offset > 0 {
		// Simulate abrupt drop / connection hijack on final slice.
		hj, ok := w.(http.Hijacker)
		if ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
				return
			}
		}
		http.Error(w, "dropped", http.StatusBadGateway)
		return
	}

	slice := full[offset:]
	sum := sha256.Sum256(slice)
	shaHex := hex.EncodeToString(sum[:])
	if fault == faultLogBadSliceSHA {
		shaHex = strings.Repeat("0", 64)
	}
	w.Header().Set("X-AP-Stream", stream)
	w.Header().Set("X-AP-Offset", strconv.FormatInt(offset, 10))
	w.Header().Set("X-AP-Next-Offset", strconv.Itoa(len(full)))
	w.Header().Set("X-AP-Total-Bytes", strconv.Itoa(len(full)))
	w.Header().Set("X-AP-Emitted-Bytes", strconv.Itoa(len(full)))
	w.Header().Set("X-AP-Truncated", "false")
	w.Header().Set("X-AP-EOF", "true")
	w.Header().Set("X-AP-Slice-SHA256", shaHex)
	w.Header().Set("X-AP-Source", "sandbox")
	_, _ = w.Write(slice)
}

func (m *mockSandboxServer) handleExport(w http.ResponseWriter, fault faultMode) {
	m.mu.Lock()
	marker := m.marker
	m.mu.Unlock()

	r1 := []byte("round1-result:" + marker + "\n")
	r2 := []byte("round2-result:" + marker + "\n")
	r1Sum := sha256.Sum256(r1)
	r2Sum := sha256.Sum256(r2)

	var tarBuf bytes.Buffer
	gw := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gw)
	writeReg := func(name string, data []byte) {
		_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))})
		_, _ = tw.Write(data)
	}
	r1Name := "workspace/result-1.txt"
	if fault == faultExportUnsafePath {
		r1Name = "../escape.txt"
	}
	writeReg(r1Name, r1)
	writeReg("workspace/result-2.txt", r2)
	_ = tw.Close()
	_ = gw.Close()

	archiveBytes := tarBuf.Bytes()
	archSum := sha256.Sum256(archiveBytes)
	manifest := SandboxExportManifest{
		ManifestVersion:   "v1",
		Complete:          fault != faultExportIncompleteManifest,
		Source:            "sandbox",
		SandboxID:         m.sandboxID,
		PodUID:            m.podUID,
		ExportedAt:        time.Now().UTC().Format(time.RFC3339),
		ArchiveSHA256:     hex.EncodeToString(archSum[:]),
		ArchiveBytes:      int64(len(archiveBytes)),
		UncompressedBytes: int64(len(r1) + len(r2)),
		EntryCount:        2,
		Entries: []SandboxExportManifestEntry{
			{Path: r1Name, Kind: "file", Size: int64(len(r1)), Mode: "0644", SHA256: hex.EncodeToString(r1Sum[:])},
			{Path: "workspace/result-2.txt", Kind: "file", Size: int64(len(r2)), Mode: "0644", SHA256: hex.EncodeToString(r2Sum[:])},
		},
	}
	switch fault {
	case faultExportBadArchiveSHA:
		manifest.ArchiveSHA256 = strings.Repeat("f", 64)
	case faultExportBadEntrySHA:
		manifest.Entries[0].SHA256 = strings.Repeat("e", 64)
	case faultExportEntryCountMismatch:
		manifest.EntryCount = 3
	}
	manifestJSON, _ := json.Marshal(manifest)

	const boundary = "ap-sandbox-smoke-boundary"
	w.Header().Set("Content-Type", "multipart/mixed; boundary="+boundary)
	w.Header().Set("X-AP-Export-Format", "multipart-tar-gzip-v1")
	w.Header().Set("X-AP-Source", "sandbox")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	if fault == faultExportTruncatedArchive {
		_, _ = fmt.Fprintf(w, "--%s\r\nContent-Type: application/gzip\r\nContent-Disposition: attachment; name=\"archive\"; filename=\"export.tar.gz\"\r\n\r\n", boundary)
		_, _ = w.Write(archiveBytes[:len(archiveBytes)/2])
		return
	}

	_, _ = fmt.Fprintf(w, "--%s\r\nContent-Type: application/gzip\r\nContent-Disposition: attachment; name=\"archive\"; filename=\"export.tar.gz\"\r\n\r\n", boundary)
	_, _ = w.Write(archiveBytes)
	_, _ = fmt.Fprint(w, "\r\n")

	if fault == faultExportMissingManifest {
		_, _ = fmt.Fprintf(w, "--%s--\r\n", boundary)
		return
	}

	_, _ = fmt.Fprintf(w, "--%s\r\nContent-Type: application/json\r\nContent-Disposition: attachment; name=\"manifest\"; filename=\"manifest.json\"\r\n\r\n", boundary)
	_, _ = w.Write(manifestJSON)
	_, _ = fmt.Fprint(w, "\r\n")

	if fault == faultExportMissingClosingBoundary {
		// Deliberately omit `--<boundary>--`!
		return
	}
	_, _ = fmt.Fprintf(w, "--%s--\r\n", boundary)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErrJSON(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": msg,
			"status":  status,
			"traceId": "test-trace",
		},
	})
}

type failingCommitter struct {
	inner     OSDiskCommitter
	failWrite bool
}

func (f *failingCommitter) WriteAtomic(dstPath string, data []byte) error {
	if f.failWrite && !strings.HasSuffix(dstPath, "correlation.json") {
		return errors.New("injected local disk write failure: no space left on device")
	}
	return f.inner.WriteAtomic(dstPath, data)
}

func (f *failingCommitter) CommitFile(tmpSrc, dstPath string) error {
	if f.failWrite {
		_ = os.Remove(tmpSrc)
		return errors.New("injected local disk commit failure: no space left on device")
	}
	return f.inner.CommitFile(tmpSrc, dstPath)
}

func TestSmokeHappyPath(t *testing.T) {
	srv := newMockSandboxServer(t)
	outDir := t.TempDir()
	client, err := NewClient(srv.server.URL, "test-caller-token", "", 5*time.Second, 5*time.Second)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	runner, err := NewSmokeRunner(client, RunOptions{
		BaseURL:      srv.server.URL,
		Template:     "node24-offline",
		OutDir:       outDir,
		PollInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewSmokeRunner: %v", err)
	}
	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	rec := runner.Record()
	if !rec.Delivered || !rec.Deleted || rec.State != "terminated" {
		t.Fatalf("unexpected final record: %+v", rec)
	}
	_, execs, deletes := srv.snapshot()
	if execs != 2 || deletes != 1 {
		t.Fatalf("expected 2 execs and 1 delete, got execs=%d deletes=%d", execs, deletes)
	}
	for _, f := range []string{"export.tar.gz", "export-manifest.json", "exec1.stdout.log", "exec2.stderr.log", "correlation.json"} {
		if _, err := os.Stat(filepath.Join(outDir, f)); err != nil {
			t.Errorf("expected delivered file %s: %v", f, err)
		}
	}
}

func TestDeliveryFailureNegativesNeverDeleteAndAllowRetry(t *testing.T) {
	cases := []struct {
		name      string
		fault     faultMode
		failDisk  bool
		wantErr   string
	}{
		{"log_drop_final_slice", faultLogDropFinalSlice, false, "fetch exec1.stdout.log"},
		{"log_bad_slice_sha", faultLogBadSliceSHA, false, "sha256 mismatch"},
		{"export_truncated_archive", faultExportTruncatedArchive, false, "export archive"},
		{"export_missing_closing_boundary", faultExportMissingClosingBoundary, false, "unexpected EOF"},
		{"export_missing_manifest", faultExportMissingManifest, false, "manifest"},
		{"export_complete_false", faultExportIncompleteManifest, false, "complete=false"},
		{"export_bad_archive_sha", faultExportBadArchiveSHA, false, "archiveSha256"},
		{"export_bad_entry_sha", faultExportBadEntrySHA, false, "sha256="},
		{"export_unsafe_path", faultExportUnsafePath, false, "unsafe path"},
		{"export_entry_count_mismatch", faultExportEntryCountMismatch, false, "entryCount="},
		{"local_disk_write_failure", faultNone, true, "injected local disk"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newMockSandboxServer(t)
			srv.setFault(tc.fault)
			outDir := t.TempDir()
			fc := &failingCommitter{failWrite: tc.failDisk}

			client, err := NewClient(srv.server.URL, "test-caller-token", "", 5*time.Second, 5*time.Second)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			runner, err := NewSmokeRunner(client, RunOptions{
				BaseURL:      srv.server.URL,
				Template:     "node24-offline",
				OutDir:       outDir,
				PollInterval: 5 * time.Millisecond,
				Committer:    fc,
			})
			if err != nil {
				t.Fatalf("NewSmokeRunner: %v", err)
			}

			err = runner.Run(context.Background())
			if err == nil {
				t.Fatalf("expected failure for %s, got nil", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q did not contain %q", err.Error(), tc.wantErr)
			}

			rec := runner.Record()
			if rec.Delivered || rec.Deleted {
				t.Fatalf("delivery failure must not mark delivered/deleted: %+v", rec)
			}
			if rec.SandboxID == "" || rec.Exec1ID == "" || rec.Exec2ID == "" {
				t.Fatalf("must preserve sandboxId and execIds on failure: %+v", rec)
			}

			reqs, execs, deletes := srv.snapshot()
			if deletes != 0 {
				t.Fatalf("must NOT issue DELETE on delivery failure, got %d DELETEs (reqs=%v)", deletes, reqs)
			}
			if execs != 2 {
				t.Fatalf("must NOT re-run execs on delivery failure, got %d execs", execs)
			}

			// Verify no leftover temp files in outDir.
			entries, _ := os.ReadDir(outDir)
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".tmp") || strings.HasPrefix(e.Name(), ".tmp-") {
					t.Errorf("leaked temporary file after failure: %s", e.Name())
				}
			}

			// Now clear fault and retry delivery using preserved IDs WITHOUT re-running execs!
			srv.setFault(faultNone)
			fc.failWrite = false
			marker := "ap-marker-" + rec.RunID
			if err := runner.DeliverArtifacts(context.Background(), rec.SandboxID, rec.PodUID, SandboxExecView{ExecID: rec.Exec1ID}, SandboxExecView{ExecID: rec.Exec2ID}, marker); err != nil {
				t.Fatalf("retry delivery after clearing fault failed: %v", err)
			}
			_, execsAfter, deletesAfter := srv.snapshot()
			if execsAfter != 2 {
				t.Fatalf("retry delivery must NOT re-execute commands: got %d execs", execsAfter)
			}
			if deletesAfter != 0 {
				t.Fatalf("DeliverArtifacts itself must not DELETE: got %d deletes", deletesAfter)
			}
			// Only after verified local delivery do we delete.
			if _, _, err := client.DeleteSandbox(context.Background(), rec.SandboxID); err != nil {
				t.Fatalf("post-recovery delete failed: %v", err)
			}
		})
	}
}

func TestDeliveryRetryHandlesExpired410Cleanly(t *testing.T) {
	srv := newMockSandboxServer(t)
	srv.setFault(faultExportExpired410)
	outDir := t.TempDir()
	client, _ := NewClient(srv.server.URL, "test-caller-token", "", 5*time.Second, 5*time.Second)
	runner, _ := NewSmokeRunner(client, RunOptions{
		BaseURL:      srv.server.URL,
		Template:     "node24-offline",
		OutDir:       outDir,
		PollInterval: 5 * time.Millisecond,
	})
	err := runner.Run(context.Background())
	if err == nil {
		t.Fatal("expected 410 error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusGone || apiErr.Code != "SANDBOX_CONTENT_UNAVAILABLE" {
		t.Fatalf("expected 410 SANDBOX_CONTENT_UNAVAILABLE, got %v", err)
	}
	_, _, deletes := srv.snapshot()
	if deletes != 0 {
		t.Fatalf("must not DELETE when export returned 410, got %d", deletes)
	}
}

func TestSecurityAndIntegrityGuards(t *testing.T) {
	t.Run("rejects_redirect_without_forwarding_bearer", func(t *testing.T) {
		var leakedAuth bool
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				leakedAuth = true
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
		}))
		defer redir.Close()

		client, err := NewClient(redir.URL, "secret-caller-token", "", 5*time.Second, 5*time.Second)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		_, err = client.GetCapabilities(context.Background())
		if err == nil {
			t.Fatal("expected redirect to fail")
		}
		if leakedAuth {
			t.Fatal("redirect forwarded Authorization header to another target")
		}
	})

	t.Run("sanitizes_unstructured_remote_error_body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("proxy reflected secret-bearer-12345"))
		}))
		defer srv.Close()

		client, _ := NewClient(srv.URL, "secret-bearer-12345", "", 5*time.Second, 5*time.Second)
		_, err := client.GetCapabilities(context.Background())
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), "secret-bearer-12345") {
			t.Fatalf("error leaked remote body: %v", err)
		}
	})

	t.Run("rejects_corrupt_gzip_trailer_and_trailing_bytes", func(t *testing.T) {
		tmp := filepath.Join(t.TempDir(), "bad.tar.gz")
		data := []byte("ok\n")
		sum := sha256.Sum256(data)
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gw)
		_ = tw.WriteHeader(&tar.Header{Name: "workspace/a.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))})
		_, _ = tw.Write(data)
		_ = tw.Close()
		_ = gw.Close()
		// Corrupt trailing bytes after valid gzip stream.
		corrupt := append(buf.Bytes(), []byte("EXTRA")...)
		if err := os.WriteFile(tmp, corrupt, 0o600); err != nil {
			t.Fatal(err)
		}
		archSum := sha256.Sum256(corrupt)
		man := SandboxExportManifest{
			ManifestVersion:   "v1",
			Complete:          true,
			Source:            "sandbox",
			SandboxID:         "sbx-1",
			PodUID:            "uid-1",
			ArchiveBytes:      int64(len(corrupt)),
			ArchiveSHA256:     hex.EncodeToString(archSum[:]),
			UncompressedBytes: int64(len(data)),
			EntryCount:        1,
			Entries:           []SandboxExportManifestEntry{{Path: "workspace/a.txt", Kind: "file", Size: int64(len(data)), Mode: "0644", SHA256: hex.EncodeToString(sum[:])}},
		}
		if _, err := verifyExportArchive(tmp, man, 1024*1024); err == nil {
			t.Fatal("expected trailing bytes after gzip stream to be rejected")
		}
	})

	t.Run("rejects_entry_beneath_symlink_and_escaping_chain", func(t *testing.T) {
		if err := validateArchiveSymlinkGraph(
			map[string]struct{}{"workspace/link": {}, "workspace/link/evil.txt": {}},
			map[string]string{"workspace/link": "sub"},
		); err == nil {
			t.Fatal("expected entry beneath symlink to be rejected")
		}
		if err := validateArchiveSymlinkGraph(
			map[string]struct{}{"a/b": {}, "a/c": {}},
			map[string]string{"a/b": "..", "a/c": "b/.."},
		); err == nil {
			t.Fatal("expected escaping symlink chain to be rejected")
		}
		if err := validateArchiveSymlinkGraph(
			map[string]struct{}{"workspace/input.txt": {}, "workspace/link.txt": {}},
			map[string]string{"workspace/link.txt": "input.txt"},
		); err != nil {
			t.Fatalf("valid relative symlink rejected: %v", err)
		}
	})

	t.Run("rejects_truncated_log_before_delete", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data := []byte("r1-stdout:ok\n")
			sum := sha256.Sum256(data)
			w.Header().Set("X-AP-Stream", "stdout")
			w.Header().Set("X-AP-Offset", "0")
			w.Header().Set("X-AP-Next-Offset", strconv.Itoa(len(data)))
			w.Header().Set("X-AP-Total-Bytes", strconv.Itoa(len(data)))
			w.Header().Set("X-AP-Emitted-Bytes", strconv.Itoa(len(data)+100))
			w.Header().Set("X-AP-Truncated", "true")
			w.Header().Set("X-AP-EOF", "true")
			w.Header().Set("X-AP-Slice-SHA256", hex.EncodeToString(sum[:]))
			w.Header().Set("X-AP-Source", "sandbox")
			_, _ = w.Write(data)
		}))
		defer srv.Close()

		client, _ := NewClient(srv.URL, "tok", "", 5*time.Second, 5*time.Second)
		runner, _ := NewSmokeRunner(client, RunOptions{BaseURL: srv.URL, Template: "t", OutDir: t.TempDir()})
		err := runner.DeliverArtifacts(context.Background(), "sbx", "uid", SandboxExecView{ExecID: "e1"}, SandboxExecView{ExecID: "e2"}, "ok")
		if err == nil || !strings.Contains(err.Error(), "Truncated") {
			t.Fatalf("expected truncated log rejection, got %v", err)
		}
	})
}
