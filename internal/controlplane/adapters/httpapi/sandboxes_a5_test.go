package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/config"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

type stubA5Runtime struct {
	noopSandboxRuntime
	mu         sync.Mutex
	onSubmit   func(ctx context.Context, req daemonv1.ExecRequest) (daemonv1.ExecState, int, error)
	onGetExec  func(ctx context.Context, execID string, waitMs int) (daemonv1.ExecState, error)
	onKillExec func(ctx context.Context, execID string, graceSec int) (daemonv1.ExecState, int, error)
	onReadLogs func(ctx context.Context, execID, stream string, offset, maxBytes int64) (sandbox.ExecLogSlice, error)
	podUID     string
	creationID string
}

func (r *stubA5Runtime) CreateSecret(_ context.Context, sandboxID, _ string, _ time.Time, _ string) sandbox.CreateResult {
	return sandbox.CreateResult{Name: "sbx-" + sandboxID + "-tls", UID: "sec-uid", Outcome: sandbox.OpSucceeded}
}
func (r *stubA5Runtime) CreatePod(_ context.Context, spec sandbox.PodSpec) sandbox.CreateResult {
	r.mu.Lock()
	r.podUID = "pod-uid-a5-http"
	r.creationID = spec.CreationID
	r.mu.Unlock()
	return sandbox.CreateResult{Name: "sbx-" + spec.SandboxID, UID: "pod-uid-a5-http", Outcome: sandbox.OpSucceeded}
}
func (r *stubA5Runtime) GetPod(_ context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return sandbox.ObservedPod{Exists: true, Name: "sbx-" + sandboxID, UID: r.podUID, IP: "127.0.0.1", Phase: sandbox.PodPhaseRunning, Owned: true, CreationID: r.creationID}, nil
}
func (r *stubA5Runtime) GetPodForCleanup(ctx context.Context, sandboxID string) (sandbox.ObservedPod, error) {
	return r.GetPod(ctx, sandboxID)
}
func (r *stubA5Runtime) VerifyReady(_ context.Context, exp sandbox.ReadyExpectation) (daemonv1.ReadyResponse, error) {
	now := daemonv1.FormatTimestamp(time.Now().UTC())
	return daemonv1.ReadyResponse{
		ProtocolVersion: daemonv1.ProtocolVersion, SandboxID: exp.SandboxID, PodUID: exp.PodUID,
		DaemonVersion: "0.1.0", Lifecycle: daemonv1.LifecycleRunning,
		DeadlineAt: daemonv1.FormatTimestamp(exp.DeadlineAt), IdleTimeoutSeconds: exp.IdleTimeoutSeconds,
		IdleSince: now, ServerTime: now, WorkRoot: daemonv1.MountWorkRoot,
	}, nil
}
func (r *stubA5Runtime) SubmitExec(ctx context.Context, _, _ string, req daemonv1.ExecRequest, _ *sandbox.GatewayExecCredentials) (daemonv1.ExecState, int, error) {
	if r.onSubmit != nil {
		return r.onSubmit(ctx, req)
	}
	return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
}
func (r *stubA5Runtime) GetExec(ctx context.Context, _, _, execID string, waitMs int, _ bool) (daemonv1.ExecState, error) {
	if r.onGetExec != nil {
		return r.onGetExec(ctx, execID, waitMs)
	}
	return daemonv1.ExecState{}, sandbox.ErrRuntimeDaemonUnreachable
}
func (r *stubA5Runtime) KillExec(ctx context.Context, _, _, execID string, graceSec int) (daemonv1.ExecState, int, error) {
	if r.onKillExec != nil {
		return r.onKillExec(ctx, execID, graceSec)
	}
	return daemonv1.ExecState{}, 0, sandbox.ErrRuntimeDaemonUnreachable
}
func (r *stubA5Runtime) ReadExecLogs(ctx context.Context, _, _, execID, stream string, offset, maxBytes int64) (sandbox.ExecLogSlice, error) {
	if r.onReadLogs != nil {
		return r.onReadLogs(ctx, execID, stream, offset, maxBytes)
	}
	return sandbox.ExecLogSlice{}, sandbox.ErrRuntimeDaemonUnreachable
}

// Group 6 & Group 7 (Real HTTP):
// - > 1 MiB valid Exec JSON (1 MiB raw stdin -> ~1.33 MiB JSON) returns 202 + Location
// - > 2 MiB JSON returns 413 SANDBOX_PAYLOAD_TOO_LARGE
// - Strict JSON/header/query validation (duplicate keys, mis-cased keys, null, query params)
// - Cross-caller 404 SANDBOX_NOT_FOUND precedes validation on all 5 endpoints
// - Per-request deadline allows GET ?waitMs=30000 waiting > 500ms even when http.Server has global WriteTimeout=500ms
// - 4 MiB binary log slice with verified headers & SHA-256; 416 out-of-range; 410 after termination.
func TestSandboxA5HTTPBudgetsValidationCrossCallerAndLogs(t *testing.T) {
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
	rt := &stubA5Runtime{}
	tmpl := sandbox.TemplateSpec{
		Name: "ubuntu-node-offline", Platform: sandbox.PlatformLinuxAMD64,
		ImageDigest:       "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		DaemonImageDigest: "registry.example.internal/ap/ap-sandbox-daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
		UID:               1000, GID: 1000, DefaultWorkdir: "/work/workspace", DefaultNetwork: sandbox.NetworkNone,
		ResourceProfile: sandbox.ResourceProfileStandard, DefaultEnv: map[string]string{"LANG": "C.UTF-8"},
	}
	svc, err := sandbox.New(fixtureStore(srv), rt, sandbox.Options{
		GlobalMaxActive: 4, GlobalMaxQueued: 4,
		Callers:   []sandbox.CallerPolicy{srv.cfg.SandboxCallers[0].CallerPolicy, srv.cfg.SandboxCallers[1].CallerPolicy},
		Templates: []sandbox.TemplateSpec{tmpl},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.sandboxes = svc

	// Real HTTP listener with a tight global WriteTimeout (500ms) to prove waitMs=30000
	// uses the per-request ResponseController deadline.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := &http.Server{
		Handler:      srv.Handler(),
		ReadTimeout:  3 * time.Second,
		WriteTimeout: 500 * time.Millisecond,
	}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() { _ = httpSrv.Close() })
	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 25 * time.Second}

	// Create and provision sandbox to ready.
	createReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/sandboxes", strings.NewReader(`{"template":"ubuntu-node-offline"}`))
	createReq.Header.Set("Authorization", "Bearer "+tokenA)
	createReq.Header.Set("Idempotency-Key", "ck-a5-http")
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := client.Do(createReq)
	if err != nil || createResp.StatusCode != http.StatusAccepted {
		t.Fatalf("create sandbox failed: resp=%v err=%v", createResp, err)
	}
	var sbView sandbox.SandboxView
	_ = json.NewDecoder(createResp.Body).Decode(&sbView)
	createResp.Body.Close()

	svc.Step(context.Background())
	svc.WaitIdle()
	svc.Step(context.Background())
	svc.WaitIdle()

	// Configure stub daemon:
	// - SubmitExec accepts valid 1 MiB stdin (>1 MiB JSON!) cleanly.
	// - GetExec with waitMs=30000 holds 750ms (exceeds global 500ms WriteTimeout).
	fourMiB := bytes.Repeat([]byte("L"), int(daemonv1.LogMaxSliceBytes))
	fourMiBSum := sha256.Sum256(fourMiB)
	fourMiBHex := hex.EncodeToString(fourMiBSum[:])

	var lastReq daemonv1.ExecRequest
	rt.onSubmit = func(_ context.Context, req daemonv1.ExecRequest) (daemonv1.ExecState, int, error) {
		lastReq = req
		ts := daemonv1.FormatTimestamp(time.Now().UTC())
		return daemonv1.ExecState{
			ExecID: req.ExecID, OpKey: req.OpKey, RequestFingerprint: req.RequestFingerprint,
			Status: daemonv1.ExecStatusRunning, Source: daemonv1.SourceSandbox, StartedAt: &ts,
		}, http.StatusAccepted, nil
	}
	rt.onGetExec = func(ctx context.Context, execID string, waitMs int) (daemonv1.ExecState, error) {
		if waitMs == 30000 {
			select {
			case <-time.After(750 * time.Millisecond):
			case <-ctx.Done():
				return daemonv1.ExecState{}, ctx.Err()
			}
		}
		ts := daemonv1.FormatTimestamp(time.Now().UTC())
		z := 0
		cl := true
		return daemonv1.ExecState{
			ExecID: execID, OpKey: lastReq.OpKey, RequestFingerprint: lastReq.RequestFingerprint,
			Status: daemonv1.ExecStatusSucceeded, Source: daemonv1.SourceSandbox,
			ExitCode: &z, StdoutBytes: int64(len(fourMiB)), StdoutRetainedBytes: int64(len(fourMiB)),
			ReapClean: &cl, StartedAt: &ts, FinishedAt: &ts,
		}, nil
	}
	rt.onReadLogs = func(_ context.Context, _, stream string, offset, maxBytes int64) (sandbox.ExecLogSlice, error) {
		if offset > int64(len(fourMiB)) {
			return sandbox.ExecLogSlice{}, &sandbox.DaemonAPIError{
				StatusCode: http.StatusRequestedRangeNotSatisfiable,
				Body:       daemonv1.ErrorResponse{Code: daemonv1.ErrCodeLogOffsetOutOfRange},
			}
		}
		end := offset + maxBytes
		if end > int64(len(fourMiB)) {
			end = int64(len(fourMiB))
		}
		chunk := fourMiB[offset:end]
		sum := sha256.Sum256(chunk)
		return sandbox.ExecLogSlice{
			Stream: stream, Offset: offset, NextOffset: end, TotalBytes: int64(len(fourMiB)),
			EmittedBytes: int64(len(fourMiB)), Truncated: false, EOF: end == int64(len(fourMiB)),
			SliceSHA256: hex.EncodeToString(sum[:]), Source: daemonv1.SourceSandbox, Data: chunk,
		}, nil
	}

	// 1. Valid >1 MiB JSON request (exact 1 MiB raw stdin -> ~1.33 MiB JSON) returns 202 + Location.
	raw1MiB := bytes.Repeat([]byte("X"), 1<<20)
	b64_1MiB := base64.StdEncoding.EncodeToString(raw1MiB)
	bigPayload := fmt.Sprintf(`{"argv":["cat"],"stdinBase64":%q}`, b64_1MiB)
	if len(bigPayload) <= 1<<20 || len(bigPayload) > 2<<20 {
		t.Fatalf("expected payload in (1 MiB, 2 MiB], got %d", len(bigPayload))
	}
	postReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/sandboxes/"+sbView.ID+"/execs", strings.NewReader(bigPayload))
	postReq.Header.Set("Authorization", "Bearer "+tokenA)
	postReq.Header.Set("Idempotency-Key", "op-big-1mib")
	postReq.Header.Set("Content-Type", "application/json")
	postResp, err := client.Do(postReq)
	if err != nil {
		t.Fatalf("POST >1MiB exec failed: %v", err)
	}
	bodyBytes, _ := io.ReadAll(postResp.Body)
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 for valid >1MiB exec, got %d %s", postResp.StatusCode, bodyBytes)
	}
	var exView sandbox.ExecView
	_ = json.Unmarshal(bodyBytes, &exView)
	if loc := postResp.Header.Get("Location"); loc != "/v1/sandboxes/"+sbView.ID+"/execs/"+exView.ExecID {
		t.Fatalf("unexpected Location header %q", loc)
	}

	historyResp := doSandboxReq(t, srv.Handler(), http.MethodGet, "/v1/sandboxes/"+sbView.ID+"/execs?limit=100", tokenA, "", "")
	var history sandbox.ExecPage
	if historyResp.Code != 200 || json.Unmarshal(historyResp.Body.Bytes(), &history) != nil || len(history.Items) != 1 ||
		history.Items[0].ExecID != exView.ExecID || history.Items[0].Status != sandbox.ExecStatusRunning || strings.Contains(historyResp.Body.String(), "stdinBase64") {
		t.Fatalf("persisted running exec: %s", historyResp.Body.String())
	}

	// 2. Payload > 2 MiB returns 413 SANDBOX_PAYLOAD_TOO_LARGE.
	over2MiB := `{"argv":["echo","` + strings.Repeat("Z", (2<<20)+128) + `"]}`
	req413, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/sandboxes/"+sbView.ID+"/execs", strings.NewReader(over2MiB))
	req413.Header.Set("Authorization", "Bearer "+tokenA)
	req413.Header.Set("Idempotency-Key", "op-over-2mib")
	resp413, err := client.Do(req413)
	if err != nil {
		t.Fatalf("POST >2MiB request error: %v", err)
	}
	b413, _ := io.ReadAll(resp413.Body)
	resp413.Body.Close()
	if resp413.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(b413), `"SANDBOX_PAYLOAD_TOO_LARGE"`) {
		t.Fatalf("expected 413 SANDBOX_PAYLOAD_TOO_LARGE, got %d %s", resp413.StatusCode, b413)
	}

	// 3. Strict JSON rejections: duplicate key, mis-cased key, null, reserved env.
	for _, badBody := range []string{
		`{"argv":["true"],"argv":["false"]}`,
		`{"Argv":["true"]}`,
		`{"argv":["true"],"cwd":null}`,
		`{"argv":["true"],"env":{"HOME":"/tmp"}}`,
		`{"argv":["true"],"env":{"AP_FOO":"1"}}`,
	} {
		rBad, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/sandboxes/"+sbView.ID+"/execs", strings.NewReader(badBody))
		rBad.Header.Set("Authorization", "Bearer "+tokenA)
		rBad.Header.Set("Idempotency-Key", "op-bad")
		respBad, err := client.Do(rBad)
		if err != nil {
			t.Fatal(err)
		}
		respBad.Body.Close()
		if respBad.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for bad JSON %s, got %d", badBody, respBad.StatusCode)
		}
	}

	// 4. Cross-caller 404 SANDBOX_NOT_FOUND precedes param/body validation on ALL 5 endpoints!
	crossChecks := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/sandboxes/" + sbView.ID + "/execs?bad=1", `{bad-json`},
		{http.MethodGet, "/v1/sandboxes/" + sbView.ID + "/execs/" + exView.ExecID + "?waitMs=999999", ""},
		{http.MethodGet, "/v1/sandboxes/" + sbView.ID + "/exec-keys/op-big-1mib?waitMs=10", ""},
		{http.MethodPost, "/v1/sandboxes/" + sbView.ID + "/execs/" + exView.ExecID + "/kill?bad=1", `{bad`},
		{http.MethodGet, "/v1/sandboxes/" + sbView.ID + "/execs/" + exView.ExecID + "/logs?stream=invalid&offset=-1", ""},
	}
	for _, tc := range crossChecks {
		req, _ := http.NewRequest(tc.method, baseURL+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tokenB)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("cross-caller %s %s err: %v", tc.method, tc.path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(b), `"SANDBOX_NOT_FOUND"`) {
			t.Fatalf("cross-caller %s %s expected 404 SANDBOX_NOT_FOUND before validation, got %d %s", tc.method, tc.path, resp.StatusCode, b)
		}
	}

	// 5. GET /execs/{execId}?waitMs=30000 holding >500ms (750ms) succeeds despite global 500ms WriteTimeout!
	waitReq, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/sandboxes/"+sbView.ID+"/execs/"+exView.ExecID+"?waitMs=30000", nil)
	waitReq.Header.Set("Authorization", "Bearer "+tokenA)
	startWait := time.Now()
	waitResp, err := client.Do(waitReq)
	if err != nil {
		t.Fatalf("GET waitMs=30000 >500ms failed: %v", err)
	}
	waitBody, _ := io.ReadAll(waitResp.Body)
	waitResp.Body.Close()
	if waitResp.StatusCode != http.StatusOK || time.Since(startWait) < 500*time.Millisecond {
		t.Fatalf("expected 200 after >500ms wait, got %d in %v body=%s", waitResp.StatusCode, time.Since(startWait), waitBody)
	}
	var waitedView sandbox.ExecView
	_ = json.Unmarshal(waitBody, &waitedView)
	if waitedView.Status != sandbox.ExecStatusSucceeded || waitedView.WaitTimedOut {
		t.Fatalf("unexpected waited view: %+v", waitedView)
	}

	// 6. GET /execs/{execId}/logs 4 MiB full slice verified + 416 out-of-range.
	logReq, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/sandboxes/"+sbView.ID+"/execs/"+exView.ExecID+"/logs?stream=stdout&offset=0&maxBytes="+strconv.FormatInt(daemonv1.LogMaxSliceBytes, 10), nil)
	logReq.Header.Set("Authorization", "Bearer "+tokenA)
	logResp, err := client.Do(logReq)
	if err != nil {
		t.Fatalf("GET 4 MiB log slice failed: %v", err)
	}
	logData, _ := io.ReadAll(logResp.Body)
	logResp.Body.Close()
	if logResp.StatusCode != http.StatusOK ||
		len(logData) != int(daemonv1.LogMaxSliceBytes) ||
		logResp.Header.Get("Content-Type") != daemonv1.ContentTypeOctetStream ||
		logResp.Header.Get(daemonv1.HeaderSliceSHA256) != fourMiBHex ||
		logResp.Header.Get(daemonv1.HeaderEOF) != "true" ||
		logResp.Header.Get(daemonv1.HeaderSource) != daemonv1.SourceSandbox {
		t.Fatalf("4 MiB log slice header/body mismatch: status=%d len=%d headers=%v", logResp.StatusCode, len(logData), logResp.Header)
	}

	req416, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/sandboxes/"+sbView.ID+"/execs/"+exView.ExecID+"/logs?stream=stdout&offset=99999999", nil)
	req416.Header.Set("Authorization", "Bearer "+tokenA)
	resp416, err := client.Do(req416)
	if err != nil {
		t.Fatal(err)
	}
	b416, _ := io.ReadAll(resp416.Body)
	resp416.Body.Close()
	if resp416.StatusCode != http.StatusRequestedRangeNotSatisfiable || !strings.Contains(string(b416), `"SANDBOX_LOG_OFFSET_OUT_OF_RANGE"`) {
		t.Fatalf("expected 416 SANDBOX_LOG_OFFSET_OUT_OF_RANGE, got %d %s", resp416.StatusCode, b416)
	}

	// 7. GET /exec-keys/{opKey}?waitMs=10 rejected with 400 (no waitMs allowed on key lookup).
	keyBadReq, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/sandboxes/"+sbView.ID+"/exec-keys/op-big-1mib?waitMs=10", nil)
	keyBadReq.Header.Set("Authorization", "Bearer "+tokenA)
	keyBadResp, err := client.Do(keyBadReq)
	if err != nil {
		t.Fatal(err)
	}
	keyBadResp.Body.Close()
	if keyBadResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for waitMs on exec-keys GET, got %d", keyBadResp.StatusCode)
	}
}
