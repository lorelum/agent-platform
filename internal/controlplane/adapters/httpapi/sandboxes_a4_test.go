package httpapi

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/kubernetes/k8stest"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func makeTestTarGz(t *testing.T, files map[string]string, symlinkName, symlinkTarget string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, body := range files {
		mode := int64(0o644)
		if strings.HasSuffix(name, ".sh") {
			mode = 0o755
		}
		_ = tw.WriteHeader(&tar.Header{
			Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(body)), ModTime: time.Now().UTC(),
		})
		_, _ = tw.Write([]byte(body))
	}
	if symlinkName != "" && runtime.GOOS != "windows" {
		_ = tw.WriteHeader(&tar.Header{
			Name: symlinkName, Typeflag: tar.TypeSymlink, Linkname: symlinkTarget, Mode: 0o777, ModTime: time.Now().UTC(),
		})
	}
	_ = tw.Close()
	_ = gw.Close()
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestSandboxA4EndToEndHTTPAuthIsolationAndExportRetry(t *testing.T) {
	srv := newTestServer(t, genTestBearer(t))
	tokenA := genTestBearer(t)
	tokenB := genTestBearer(t)
	srv.cfg.SandboxEnabled = true
	srv.cfg.SandboxGlobalMaxActive = 4
	srv.cfg.SandboxGlobalMaxQueued = 4
	srv.cfg.SandboxCallers = []config.SandboxCaller{
		{CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}, Tokens: []string{tokenA}},
		{CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-b", MaxActive: 2, MaxQueued: 2}, Tokens: []string{tokenB}},
	}
	rt := k8stest.NewSandboxRuntime(t)
	tmpl := sandbox.TemplateSpec{
		Name: "ubuntu-node-offline", Platform: sandbox.PlatformLinuxAMD64,
		ImageDigest:       "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		DaemonImageDigest: "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
		UID:               1000, GID: 1000, DefaultWorkdir: "/work/workspace", DefaultNetwork: sandbox.NetworkNone, ResourceProfile: sandbox.ResourceProfileStandard,
	}
	svc, err := sandbox.New(fixtureStore(srv), rt, sandbox.Options{
		GlobalMaxActive: 4, GlobalMaxQueued: 4,
		Callers:   []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}, {CallerID: "caller-b", MaxActive: 2, MaxQueued: 2}},
		Templates: []sandbox.TemplateSpec{tmpl},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.sandboxes = svc

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	httpClient := ts.Client()

	createReady := func(token, createKey string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes", strings.NewReader(`{"template":"ubuntu-node-offline"}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", createKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusAccepted {
			t.Fatalf("create sandbox failed: err=%v status=%v", err, resp)
		}
		var view sandbox.SandboxView
		_ = json.NewDecoder(resp.Body).Decode(&view)
		resp.Body.Close()
		for range 5 {
			svc.Step(context.Background())
			svc.WaitIdle()
		}
		return view.ID
	}

	sb1 := createReady(tokenA, "ck-a-1")
	sb2 := createReady(tokenA, "ck-a-2")

	// Cross-caller 404 SANDBOX_NOT_FOUND takes priority over malformed headers/body/query.
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/v1/sandboxes/" + sb1 + "/uploads?waitMs=10", "bad"},
		{http.MethodGet, "/v1/sandboxes/" + sb1 + "/upload-keys/any?waitMs=10", ""},
		{http.MethodPost, "/v1/sandboxes/" + sb1 + "/exports?waitMs=10", "{not-json"},
		{http.MethodGet, "/v1/sandboxes/" + sb1 + "/files?path=../x", ""},
		{http.MethodGet, "/v1/sandboxes/" + sb1 + "/execs?limit=0", ""},
		{http.MethodGet, "/v1/sandboxes/" + sb1 + "/execs?cursor=bad", ""},
	} {
		req, _ := http.NewRequest(tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tokenB)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(raw), `"SANDBOX_NOT_FOUND"`) {
			t.Fatalf("cross-caller %s %s expected 404 SANDBOX_NOT_FOUND, got %d %s", tc.method, tc.path, resp.StatusCode, raw)
		}
	}

	// 2. Upload directory to sb1 and reuse SAME uploadKey on sb2 (cross-sandbox key isolation!).
	payload := make([]byte, 4<<20)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	archive, archiveSHA := makeTestTarGz(t, map[string]string{
		"out/result.txt": string(payload),
		"empty":          "",
		"run.sh":         "#!/bin/sh\necho ok\n",
	}, "out/latest", "result.txt")

	doUpload := func(sbID, key, mode, target, sha, ct string, body []byte) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+sbID+"/uploads", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokenA)
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set(daemonv1.HeaderUploadMode, mode)
		req.Header.Set(daemonv1.HeaderUploadTarget, target)
		req.Header.Set(daemonv1.HeaderContentSHA256, sha)
		req.Header.Set("Content-Type", ct)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, raw
	}

	resp, raw := doUpload(sb1, "shared-key", daemonv1.UploadModeDirectory, "/work/workspace", archiveSHA, daemonv1.ContentTypeGzip, archive)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload sb1 status=%d body=%s", resp.StatusCode, raw)
	}
	resp, raw = doUpload(sb2, "shared-key", daemonv1.UploadModeDirectory, "/work/workspace", archiveSHA, daemonv1.ContentTypeGzip, archive)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("same uploadKey on sb2 should succeed independently, got %d %s", resp.StatusCode, raw)
	}

	file := func(ctx context.Context, query string, want int) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/sandboxes/"+sb1+"/files?"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tokenA)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			defer resp.Body.Close()
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			t.Fatalf("files %s: %s %s", query, resp.Status, msg)
		}
		return resp
	}
	for query, want := range map[string]int{
		"": 400, "path=outputs/a&path=outputs/b": 400, "path=outputs/a&x=1": 400,
		"path=%2Fwork%2Foutputs%2Fa": 400, "path=workspace%2F..%2Foutputs": 400, "path=workspace//out": 400,
		"path=other/file": 400, "path=workspace/missing": 404, "path=workspace/out": 422,
	} {
		file(t.Context(), query, want).Body.Close()
	}
	if runtime.GOOS != "windows" {
		file(t.Context(), "path=workspace/out/latest", 422).Body.Close()
		file(t.Context(), "path=workspace/out/latest/child", 422).Body.Close()
	}
	const resultQuery = "path=workspace%2Fout%2Fresult.txt"
	view, err := svc.Get(t.Context(), "caller-a", sb1)
	if err != nil || view.PodUID == nil {
		t.Fatalf("missing ready Pod identity: %v", err)
	}
	fileCtx, cancelFile := context.WithCancel(t.Context())
	interrupted := file(fileCtx, resultQuery, 200)
	cancelFile()
	_, readFileErr := io.Copy(io.Discard, interrupted.Body)
	interrupted.Body.Close()
	if readFileErr == nil {
		t.Fatal("cancelled file reported complete")
	}
	// Closing the client connection does not synchronously release the daemon slot.
	waitCtx, stopWaiting := context.WithTimeout(t.Context(), 3*time.Second)
	defer stopWaiting()
	for {
		status, err := rt.GetDaemonStatus(waitCtx, sb1, *view.PodUID)
		if err != nil {
			t.Fatal(err)
		}
		if status.ActiveOp == nil {
			break
		}
		select {
		case <-waitCtx.Done():
			t.Fatal("interrupted download still holds daemon slot")
		case <-time.After(10 * time.Millisecond):
		}
	}
	for query, want := range map[string][]byte{resultQuery: payload, "path=workspace/empty": nil} {
		got := file(t.Context(), query, 200)
		data, err := io.ReadAll(got.Body)
		got.Body.Close()
		if err != nil || !bytes.Equal(data, want) || got.ContentLength != int64(len(want)) ||
			got.Header.Get(daemonv1.HeaderContentSHA256) != fmt.Sprintf("%x", sha256.Sum256(want)) ||
			got.Header.Get(daemonv1.HeaderSource) != daemonv1.SourceSandbox ||
			got.Header.Get("Content-Type") != daemonv1.ContentTypeOctetStream || got.Header.Get("Cache-Control") != "no-store" ||
			got.Header.Get("Content-Disposition") != "attachment" || got.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("file %s: %d bytes %v %v", query, len(data), got.Header, err)
		}
	}

	// 3. GET /upload-keys/{key} rejects ?waitMs=100 -> 400 INVALID_ARGUMENT; clean GET returns 200.
	reqBadWait, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/sandboxes/"+sb1+"/upload-keys/shared-key?waitMs=100", nil)
	reqBadWait.Header.Set("Authorization", "Bearer "+tokenA)
	respWait, _ := httpClient.Do(reqBadWait)
	respWait.Body.Close()
	if respWait.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for waitMs on upload-key GET, got %d", respWait.StatusCode)
	}

	// 4. Duplicate header & wrong Content-Type (415) & oversized export JSON >16 KiB (413).
	resp415, _ := doUpload(sb1, "k-415", daemonv1.UploadModeDirectory, "/work/inputs/x", archiveSHA, daemonv1.ContentTypeOctetStream, archive)
	if resp415.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for mismatched Content-Type, got %d", resp415.StatusCode)
	}
	hugeJSON := `{"paths":["workspace"],"exclude":["` + strings.Repeat("a", 17000) + `"]}`
	reqHuge, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+sb1+"/exports", strings.NewReader(hugeJSON))
	reqHuge.Header.Set("Authorization", "Bearer "+tokenA)
	respHuge, _ := httpClient.Do(reqHuge)
	respHuge.Body.Close()
	if respHuge.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >16KiB export JSON, got %d", respHuge.StatusCode)
	}

	// The exact public limit, omitted format and literal HTML/line separators
	// must reach the daemon without growing during JSON re-encoding.
	var excludes []string
	for i := range 16 {
		excludes = append(excludes, fmt.Sprintf(`"skip%d%s"`, i, strings.Repeat("<>&\u2028\u2029", 110)))
	}
	expReq := `{"paths":["workspace/out"],"exclude":[` + strings.Join(excludes, ",") + `]}`
	expReq += strings.Repeat(" ", int(daemonv1.ExportMaxRequestBodyBytes)-len(expReq))
	download := func(ctx context.Context) *http.Response {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/sandboxes/"+sb1+"/exports", strings.NewReader(expReq))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tokenA)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("export: %s", resp.Status)
		}
		return resp
	}
	ctx, cancel := context.WithCancel(t.Context())
	partial := download(ctx)
	if _, err := io.ReadFull(partial.Body, make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	cancel()
	_, readErr := io.Copy(io.Discard, partial.Body)
	partial.Body.Close()
	if readErr == nil {
		t.Fatal("interrupted download reported complete")
	}

	// Retry against the same live workspace. The independent smoke client owns
	// exhaustive archive, manifest and local publication failure checks.
	full := download(t.Context())
	defer full.Body.Close()
	media, params, err := mime.ParseMediaType(full.Header.Get("Content-Type"))
	if err != nil || media != "multipart/mixed" || full.Header.Get(daemonv1.HeaderSource) != daemonv1.SourceSandbox || full.Header.Get(daemonv1.HeaderExportFormat) != daemonv1.ExportHeaderFormatV1 || full.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("export headers: %v", full.Header)
	}
	parts := multipart.NewReader(full.Body, params["boundary"])
	archivePart, err := parts.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	size, err := io.Copy(hash, archivePart)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := parts.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	var manifest daemonv1.ExportManifest
	if err := json.NewDecoder(receipt).Decode(&manifest); err != nil || !manifest.Complete || manifest.SandboxID != sb1 || manifest.ArchiveBytes != size || manifest.ArchiveSHA256 != hex.EncodeToString(hash.Sum(nil)) {
		t.Fatalf("incomplete re-export: %v %v", manifest, err)
	}
	if _, err := parts.NextPart(); err != io.EOF {
		t.Fatalf("multipart end: %v", err)
	}

	// Only after verified export succeeds, caller calls DELETE -> terminates -> export returns 410 while upload-key GET stays 200 with contentAvailable=false.
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/v1/sandboxes/"+sb1, nil)
	delReq.Header.Set("Authorization", "Bearer "+tokenA)
	delResp, err := httpClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusAccepted {
		t.Fatalf("DELETE failed: err=%v status=%v", err, delResp)
	}
	delResp.Body.Close()
	for range 4 {
		svc.Step(context.Background())
		svc.WaitIdle()
	}

	// Export on terminated sandbox -> 410 SANDBOX_CONTENT_UNAVAILABLE.
	expAfterReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+sb1+"/exports", strings.NewReader(expReq))
	expAfterReq.Header.Set("Authorization", "Bearer "+tokenA)
	expAfterResp, _ := httpClient.Do(expAfterReq)
	expAfterBody, _ := io.ReadAll(expAfterResp.Body)
	expAfterResp.Body.Close()
	if expAfterResp.StatusCode != http.StatusGone || !strings.Contains(string(expAfterBody), `"SANDBOX_CONTENT_UNAVAILABLE"`) {
		t.Fatalf("expected 410 SANDBOX_CONTENT_UNAVAILABLE after termination, got %d %s", expAfterResp.StatusCode, expAfterBody)
	}

	file(t.Context(), resultQuery, http.StatusGone).Body.Close()

	// GET upload-key still returns 200 original receipt with contentAvailable=false during 24h retention.
	getUpReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/sandboxes/"+sb1+"/upload-keys/shared-key", nil)
	getUpReq.Header.Set("Authorization", "Bearer "+tokenA)
	getUpResp, _ := httpClient.Do(getUpReq)
	var upReceipt sandbox.UploadReceipt
	_ = json.NewDecoder(getUpResp.Body).Decode(&upReceipt)
	getUpResp.Body.Close()
	if getUpResp.StatusCode != http.StatusOK || upReceipt.Status != sandbox.UploadStatusCommitted || upReceipt.ContentAvailable {
		t.Fatalf("expected 200 committed receipt with contentAvailable=false after termination, got %d %+v", getUpResp.StatusCode, upReceipt)
	}

	// 6. Real CP HTTP multi-idle sustained upload (4.5x idleTimeout) on sb2 with short idleTimeout,
	//    plus early 409 response while client upload body is still open.
	srv.sandboxStreamIdle = 400 * time.Millisecond
	filePayload := bytes.Repeat([]byte("cp-http-multi-idle-chunk-0123456789\n"), 200)
	fileSum := sha256.Sum256(filePayload)
	fileSHA := hex.EncodeToString(fileSum[:])

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		step := len(filePayload) / 10
		for off := 0; off < len(filePayload); off += step {
			end := off + step
			if end > len(filePayload) {
				end = len(filePayload)
			}
			_, _ = pw.Write(filePayload[off:end])
			time.Sleep(180 * time.Millisecond)
		}
	}()
	slowReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+sb2+"/uploads", pr)
	slowReq.Header.Set("Authorization", "Bearer "+tokenA)
	slowReq.Header.Set("Idempotency-Key", "up-cp-multi-idle")
	slowReq.Header.Set(daemonv1.HeaderUploadMode, daemonv1.UploadModeFile)
	slowReq.Header.Set(daemonv1.HeaderUploadTarget, "/work/workspace/multi.bin")
	slowReq.Header.Set(daemonv1.HeaderContentSHA256, fileSHA)
	slowReq.Header.Set("Content-Type", daemonv1.ContentTypeOctetStream)
	slowStart := time.Now()
	slowResp, err := httpClient.Do(slowReq)
	if err != nil {
		t.Fatalf("CP HTTP multi-idle sustained upload failed after %v: %v", time.Since(slowStart), err)
	}
	slowBody, _ := io.ReadAll(slowResp.Body)
	slowResp.Body.Close()
	if slowResp.StatusCode != http.StatusCreated {
		t.Fatalf("CP HTTP multi-idle upload status=%d after %v body=%s", slowResp.StatusCode, time.Since(slowStart), slowBody)
	}

	// Early 409 SANDBOX_UPLOAD_TARGET_EXISTS while client stream is still open must return cleanly.
	earlyPR, earlyPW := io.Pipe()
	defer earlyPW.Close()
	earlyReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+sb2+"/uploads", earlyPR)
	earlyReq.Header.Set("Authorization", "Bearer "+tokenA)
	earlyReq.Header.Set("Idempotency-Key", "up-cp-early-409")
	earlyReq.Header.Set(daemonv1.HeaderUploadMode, daemonv1.UploadModeDirectory)
	earlyReq.Header.Set(daemonv1.HeaderUploadTarget, "/work/workspace") // already exists on sb2!
	earlyReq.Header.Set(daemonv1.HeaderContentSHA256, archiveSHA)
	earlyReq.Header.Set("Content-Type", daemonv1.ContentTypeGzip)
	earlyResp, err := httpClient.Do(earlyReq)
	if err != nil {
		t.Fatalf("early 409 request failed: %v", err)
	}
	earlyBody, _ := io.ReadAll(earlyResp.Body)
	earlyResp.Body.Close()
	if earlyResp.StatusCode != http.StatusConflict || !strings.Contains(string(earlyBody), "SANDBOX_UPLOAD_TARGET_EXISTS") {
		t.Fatalf("expected early 409 SANDBOX_UPLOAD_TARGET_EXISTS, got %d %s", earlyResp.StatusCode, earlyBody)
	}
}

func TestWatchEndpointDeadlineWaitsForCallbackBeforeReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	var finished atomic.Bool

	stop := watchEndpointDeadline(ctx, time.Now().Add(time.Minute), func() {
		close(started)
		<-release
		finished.Store(true)
	})
	cancel()
	<-started

	stopDone := make(chan struct{})
	go func() {
		stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
		t.Fatal("stopWatch returned while onAbort callback was still executing")
	case <-time.After(40 * time.Millisecond):
	}
	close(release)
	<-stopDone
	if !finished.Load() {
		t.Fatal("expected onAbort callback to complete before stopWatch returned")
	}
}

func TestUploadEarlyResponsesDoNotHangOnHalfOpenTCPAndReuseOnEOF(t *testing.T) {
	srv := newTestServer(t, genTestBearer(t))
	tokenA := genTestBearer(t)
	srv.cfg.SandboxEnabled = true
	srv.cfg.SandboxGlobalMaxActive = 4
	srv.cfg.SandboxGlobalMaxQueued = 4
	srv.cfg.SandboxCallers = []config.SandboxCaller{
		{CallerPolicy: sandbox.CallerPolicy{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}, Tokens: []string{tokenA}},
	}
	rt := k8stest.NewSandboxRuntime(t)
	tmpl := sandbox.TemplateSpec{
		Name: "ubuntu-node-offline", Platform: sandbox.PlatformLinuxAMD64,
		ImageDigest:       "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		DaemonImageDigest: "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
		UID:               1000, GID: 1000, DefaultWorkdir: "/work/workspace", DefaultNetwork: sandbox.NetworkNone, ResourceProfile: sandbox.ResourceProfileStandard,
	}
	svc, err := sandbox.New(fixtureStore(srv), rt, sandbox.Options{
		GlobalMaxActive: 4, GlobalMaxQueued: 4,
		Callers:   []sandbox.CallerPolicy{{CallerID: "caller-a", MaxActive: 2, MaxQueued: 2}},
		Templates: []sandbox.TemplateSpec{tmpl},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.sandboxes = svc

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	addr := ts.Listener.Addr().String()

	// A rejected Create must not wait for a small request body still in flight.
	for _, headers := range []string{"Content-Length: 100", "Idempotency-Key: oversized\r\nContent-Length: 1000000"} {
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := fmt.Fprintf(conn, "POST /v1/sandboxes HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n%s\r\n\r\n{", addr, tokenA, headers); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !resp.Close {
			t.Fatalf("early Create: %s close=%v", resp.Status, resp.Close)
		}
	}

	// Create and ready a sandbox, then seed one committed upload for key "k-conflict".
	reqCreate, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes", strings.NewReader(`{"template":"ubuntu-node-offline"}`))
	reqCreate.Header.Set("Authorization", "Bearer "+tokenA)
	reqCreate.Header.Set("Idempotency-Key", "ck-tcp-1")
	reqCreate.Header.Set("Content-Type", "application/json")
	respCreate, err := ts.Client().Do(reqCreate)
	if err != nil || respCreate.StatusCode != http.StatusAccepted {
		t.Fatalf("create sandbox failed: err=%v resp=%v", err, respCreate)
	}
	var view sandbox.SandboxView
	_ = json.NewDecoder(respCreate.Body).Decode(&view)
	respCreate.Body.Close()
	for range 5 {
		svc.Step(context.Background())
		svc.WaitIdle()
	}

	// Seed /work/workspace via a directory upload for key "k-conflict" (which also creates /work/workspace).
	seedArchive, seedSHA := makeTestTarGz(t, map[string]string{"seed.txt": "seed-data"}, "", "")
	reqSeed, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sandboxes/"+view.ID+"/uploads", bytes.NewReader(seedArchive))
	reqSeed.Header.Set("Authorization", "Bearer "+tokenA)
	reqSeed.Header.Set("Idempotency-Key", "k-conflict")
	reqSeed.Header.Set(daemonv1.HeaderUploadMode, daemonv1.UploadModeDirectory)
	reqSeed.Header.Set(daemonv1.HeaderUploadTarget, "/work/workspace")
	reqSeed.Header.Set(daemonv1.HeaderContentSHA256, seedSHA)
	reqSeed.Header.Set("Content-Type", daemonv1.ContentTypeGzip)
	respSeed, err := ts.Client().Do(reqSeed)
	if err != nil || respSeed.StatusCode != http.StatusCreated {
		t.Fatalf("seed upload failed: err=%v resp=%v", err, respSeed)
	}
	respSeed.Body.Close()

	// 1. Real TCP half-open chunked upload triggering CP SQLite 409 SANDBOX_IDEMPOTENCY_CONFLICT
	//    WITHOUT closing the client write side: client MUST receive 409 + Connection: close,
	//    and server MUST close the connection promptly (no finishRequest drain hang).
	conn409, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn409.Close()
	_ = conn409.SetDeadline(time.Now().Add(3 * time.Second))
	rawReq409 := fmt.Sprintf(
		"POST /v1/sandboxes/%s/uploads HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Authorization: Bearer %s\r\n"+
			"Idempotency-Key: k-conflict\r\n"+
			"X-AP-Upload-Mode: file\r\n"+
			"X-AP-Upload-Target: /work/workspace/other.txt\r\n"+
			"X-AP-Content-SHA256: %s\r\n"+
			"Content-Type: application/octet-stream\r\n"+
			"Transfer-Encoding: chunked\r\n\r\n"+
			"5\r\nhello\r\n", // intentionally omit terminating 0\r\n\r\n and keep write side open
		view.ID, addr, tokenA, seedSHA,
	)
	if _, err := io.WriteString(conn409, rawReq409); err != nil {
		t.Fatal(err)
	}
	br409 := bufio.NewReader(conn409)
	httpResp409, err := http.ReadResponse(br409, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("half-open 409 response read failed (possible drain hang): %v", err)
	}
	body409, _ := io.ReadAll(httpResp409.Body)
	httpResp409.Body.Close()
	if httpResp409.StatusCode != http.StatusConflict || !httpResp409.Close || !strings.Contains(string(body409), "SANDBOX_IDEMPOTENCY_CONFLICT") {
		t.Fatalf("expected 409 SANDBOX_IDEMPOTENCY_CONFLICT with Connection: close, got status=%d close=%v body=%s", httpResp409.StatusCode, httpResp409.Close, body409)
	}
	// Verify server actually released/closed the TCP connection even while client kept write side open.
	var probe [1]byte
	if _, err := br409.Read(probe[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("expected server to close TCP connection after early 409, got err=%v", err)
	}

	// 2. Real TCP half-open upload hitting auth rejection (401) must also return promptly and close.
	conn401, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn401.Close()
	_ = conn401.SetDeadline(time.Now().Add(3 * time.Second))
	rawReq401 := fmt.Sprintf(
		"POST /v1/sandboxes/%s/uploads HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Content-Length: 1024\r\n\r\npartial",
		view.ID, addr,
	)
	if _, err := io.WriteString(conn401, rawReq401); err != nil {
		t.Fatal(err)
	}
	br401 := bufio.NewReader(conn401)
	httpResp401, err := http.ReadResponse(br401, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("half-open 401 response read failed: %v", err)
	}
	_, _ = io.ReadAll(httpResp401.Body)
	httpResp401.Body.Close()
	if httpResp401.StatusCode != http.StatusUnauthorized || !httpResp401.Close {
		t.Fatalf("expected 401 with Connection: close, got status=%d close=%v", httpResp401.StatusCode, httpResp401.Close)
	}
	if _, err := br401.Read(probe[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("expected server to close TCP connection after early 401, got err=%v", err)
	}

	// 3. Normal upload read to EOF MUST preserve HTTP/1.1 keep-alive connection reuse.
	connKA, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connKA.Close()
	_ = connKA.SetDeadline(time.Now().Add(3 * time.Second))
	kaData := []byte("keepalive-body")
	kaSum := sha256.Sum256(kaData)
	kaSHA := hex.EncodeToString(kaSum[:])
	rawReqKA1 := fmt.Sprintf(
		"POST /v1/sandboxes/%s/uploads HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Authorization: Bearer %s\r\n"+
			"Idempotency-Key: k-keepalive\r\n"+
			"X-AP-Upload-Mode: file\r\n"+
			"X-AP-Upload-Target: /work/workspace/ka.txt\r\n"+
			"X-AP-Content-SHA256: %s\r\n"+
			"Content-Type: application/octet-stream\r\n"+
			"Content-Length: %d\r\n\r\n%s",
		view.ID, addr, tokenA, kaSHA, len(kaData), string(kaData),
	)
	if _, err := io.WriteString(connKA, rawReqKA1); err != nil {
		t.Fatal(err)
	}
	brKA := bufio.NewReader(connKA)
	respKA1, err := http.ReadResponse(brKA, &http.Request{Method: http.MethodPost})
	if err != nil {
		t.Fatalf("keep-alive upload read failed: %v", err)
	}
	_, _ = io.ReadAll(respKA1.Body)
	respKA1.Body.Close()
	if respKA1.StatusCode != http.StatusCreated || respKA1.Close {
		t.Fatalf("expected 201 with keep-alive preserved, got status=%d close=%v", respKA1.StatusCode, respKA1.Close)
	}
	// Send second request on the SAME TCP connection.
	rawReqKA2 := fmt.Sprintf(
		"GET /v1/sandboxes/%s/upload-keys/k-keepalive HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n\r\n",
		view.ID, addr, tokenA,
	)
	if _, err := io.WriteString(connKA, rawReqKA2); err != nil {
		t.Fatalf("write second request on reused connection failed: %v", err)
	}
	respKA2, err := http.ReadResponse(brKA, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read second response on reused connection failed: %v", err)
	}
	_, _ = io.ReadAll(respKA2.Body)
	respKA2.Body.Close()
	if respKA2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on reused keep-alive connection, got %d", respKA2.StatusCode)
	}
}

type trackingDeadlineResponseWriter struct {
	*httptest.ResponseRecorder
	detached atomic.Bool
	calls    atomic.Int32
	lateCall atomic.Bool
}

func (w *trackingDeadlineResponseWriter) SetReadDeadline(time.Time) error {
	w.calls.Add(1)
	if w.detached.Load() {
		w.lateCall.Store(true)
	}
	return nil
}

func TestCPDeadlineBodyReaderDetachPreventsLateResponseControllerAccess(t *testing.T) {
	tw := &trackingDeadlineResponseWriter{ResponseRecorder: httptest.NewRecorder()}
	rc := http.NewResponseController(tw)
	rdr := &cpDeadlineBodyReader{
		r:           strings.NewReader("abcdef"),
		ctx:         context.Background(),
		rc:          rc,
		idleTimeout: time.Second,
		absDeadline: time.Now().Add(time.Minute),
	}

	var buf [3]byte
	n, err := rdr.Read(buf[:])
	if err != nil || n != 3 || tw.calls.Load() != 1 {
		t.Fatalf("initial Read failed: n=%d err=%v calls=%d", n, err, tw.calls.Load())
	}

	rdr.Detach()
	tw.detached.Store(true)

	if _, err := rdr.Read(buf[:]); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("expected io.ErrClosedPipe after Detach, got %v", err)
	}
	rdr.AbortRead()
	if tw.lateCall.Load() || tw.calls.Load() != 1 {
		t.Fatalf("late Read/AbortRead touched ResponseController after Detach (calls=%d late=%v)", tw.calls.Load(), tw.lateCall.Load())
	}
}
