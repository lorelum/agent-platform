package gateway

import (
	"bufio"
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type sbxLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *sbxLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *sbxLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestExecPlaneSandboxAccessEvidenceSanitizedAndStreamingFlushPreserved(t *testing.T) {
	const (
		sbxAuthID     = "sbx-11111111-1111-4111-8111-111111111111"
		sbxToken      = "sbx-secret-bearer-token-do-not-log-123456"
		piAuthID      = "pi-exec-legacy-1"
		piToken       = "pi-secret-bearer-token-do-not-log-654321"
		upstreamKey   = "upstream-api-secret-key-do-not-log"
		secretReqBody = "TOP-SECRET-PROMPT-BODY-PAYLOAD"
		secretRspBody = "TOP-SECRET-RESPONSE-CHUNK"
	)

	releaseChunk2 := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: " + secretRspBody + "-1\n\n"))
		if fl != nil {
			fl.Flush()
		}
		select {
		case <-releaseChunk2:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("data: " + secretRspBody + "-2\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	t.Cleanup(upstream.Close)

	fields := upstreamFields(upstream.URL)
	fields["responses-upstream-api-key"] = upstreamKey
	store := startTestStoreWithBodyLimit(t, NewFakeSecretStore(fields), 0)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	auth := NewExecAuth(func() time.Time { return now })
	if err := auth.Register(sbxAuthID, ExecAuthorization{
		TokenSHA256:   tokenDigest(sbxToken),
		Protocols:     []string{"responses"},
		Models:        []string{"gpt-5.4"},
		MaxRequests:   10,
		MaxConcurrent: 2,
		ExpiresAt:     now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := auth.Register(piAuthID, ExecAuthorization{
		TokenSHA256:   tokenDigest(piToken),
		Protocols:     []string{"responses"},
		Models:        []string{"gpt-5.4"},
		MaxRequests:   10,
		MaxConcurrent: 2,
		ExpiresAt:     now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	var logBuf sbxLogBuffer
	plane := NewExecPlane(store, auth, ExecPlaneOptions{
		Log: log.New(&logBuf, "", 0),
	})
	execSrv := httptest.NewServer(plane)
	t.Cleanup(execSrv.Close)

	// 1. Authorized sbx- SSE request: first chunk MUST arrive before upstream releases chunk 2 (no buffering!).
	req, _ := http.NewRequest(http.MethodPost, execSrv.URL+"/v1/responses",
		strings.NewReader(`{"model":"gpt-5.4","input":"`+secretReqBody+`"}`))
	req.Header.Set("Authorization", "Bearer "+sbxToken)
	req.Header.Set("Content-Type", "application/json")
	client := execSrv.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("sbx SSE request failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	close(releaseChunk2)
	if err != nil || !strings.Contains(line, secretRspBody+"-1") {
		t.Fatalf("first SSE chunk not delivered before second: %v", err)
	}
	rest, _ := io.ReadAll(br)
	_ = resp.Body.Close()
	if !strings.Contains(string(rest), secretRspBody+"-2") {
		t.Fatalf("missing second SSE chunk: %q", string(rest))
	}

	// Wait briefly for server handler defer to write log line.
	deadline := time.Now().Add(time.Second)
	for !strings.Contains(logBuf.String(), "sandbox_exec_forward") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	logged := logBuf.String()
	for _, want := range []string{
		"sandbox_exec_forward",
		"auth_id=" + sbxAuthID,
		"protocol=responses",
		"model=gpt-5.4",
		"status=200",
		"duration_ms=",
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("log missing %q; got:\n%s", want, logged)
		}
	}
	for _, forbidden := range []string{sbxToken, upstreamKey, upstream.URL, secretReqBody, secretRspBody, "Bearer"} {
		if strings.Contains(logged, forbidden) {
			t.Fatalf("sanitized log leaked forbidden value %q:\n%s", forbidden, logged)
		}
	}

	// 2. Rejected sbx- request (disallowed model) MUST NOT emit sandbox_exec_forward.
	beforeRejected := logBuf.String()
	badReq, _ := http.NewRequest(http.MethodPost, execSrv.URL+"/v1/responses",
		strings.NewReader(`{"model":"forbidden-model","input":"x"}`))
	badReq.Header.Set("Authorization", "Bearer "+sbxToken)
	badResp, err := execSrv.Client().Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed model status = %d, want 403", badResp.StatusCode)
	}
	if logBuf.String() != beforeRejected {
		t.Fatalf("rejected request must not log forward evidence:\n%s", logBuf.String())
	}

	// 3. Legacy Pi execution (non-sbx- ID) MUST NOT emit sandbox_exec_forward and still succeeds.
	piReq, _ := http.NewRequest(http.MethodPost, execSrv.URL+"/v1/responses",
		strings.NewReader(`{"model":"gpt-5.4","input":"pi"}`))
	piReq.Header.Set("Authorization", "Bearer "+piToken)
	piResp, err := execSrv.Client().Do(piReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(piResp.Body)
	_ = piResp.Body.Close()
	if piResp.StatusCode != http.StatusOK {
		t.Fatalf("legacy Pi status = %d, want 200", piResp.StatusCode)
	}
	if strings.Contains(logBuf.String(), piAuthID) || strings.Count(logBuf.String(), "sandbox_exec_forward") != 1 {
		t.Fatalf("legacy Pi execution must not log sandbox_exec_forward:\n%s", logBuf.String())
	}
}
