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
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testToken = "exec-token-under-test"
	testID    = "exec-1"
	okEvents  = `{"type":"session","id":"s1"}
{"type":"message_end","message":{"role":"user","content":"run echo ok"}}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"echo ok"}}]}}
{"type":"message_end","message":{"role":"toolResult","content":[{"type":"text","text":"ok"}]}}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}
{"type":"agent_settled","aborted":false}
`
)

// fakeCP is a scripted control-plane execution API served over real HTTP.
// seq holds GET responses in order; the last one repeats.
type fakeCP struct {
	mu       sync.Mutex
	seq      []execution
	artifact []byte
	expired  bool   // artifact GET answers 410
	artSHA   string // X-Artifact-SHA256 override; "" = sha256 of artifact

	calls, posts, gets, cancels int
	key                         string
	req                         startRequest
	input                       []byte
}

func (f *fakeCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED")
		return
	}
	base := "/v1/executions/" + testID
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/executions":
		f.posts++
		f.key = r.Header.Get("Idempotency-Key")
		f.readForm(r)
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(execution{ID: testID, State: "accepted"})
	case r.Method == http.MethodGet && r.URL.Path == base:
		f.gets++
		rec := f.seq[min(f.gets, len(f.seq))-1]
		rec.ID = testID
		_ = json.NewEncoder(w).Encode(rec)
	case r.Method == http.MethodPost && r.URL.Path == base+"/cancel":
		f.cancels++
		_ = json.NewEncoder(w).Encode(execution{ID: testID, State: "running"})
	case r.Method == http.MethodGet && r.URL.Path == base+"/artifact":
		f.serveArtifact(w)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeCP) readForm(r *http.Request) {
	mr, err := r.MultipartReader()
	if err != nil {
		return
	}
	for {
		part, err := mr.NextPart()
		if err != nil {
			return
		}
		data, _ := io.ReadAll(part)
		switch part.FormName() {
		case "request":
			_ = json.Unmarshal(data, &f.req)
		case "input":
			f.input = data
		}
	}
}

func (f *fakeCP) serveArtifact(w http.ResponseWriter) {
	if f.expired {
		writeErr(w, http.StatusGone, "EXECUTION_ARTIFACT_EXPIRED")
		return
	}
	sum := f.artSHA
	if sum == "" {
		sum = sha256Hex(f.artifact)
	}
	w.Header().Set("X-Artifact-SHA256", sum)
	w.Header().Set("Content-Type", "application/gzip")
	_, _ = w.Write(f.artifact)
}

func writeErr(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":"redacted","status":%d,"traceId":"t"}}`, code, status)
}

func runAgainst(t *testing.T, f *fakeCP, cfg config) (report, error) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	cfg.BaseURL = srv.URL
	return run(context.Background(), cfg)
}

func testConfig() config {
	return config{
		Token:       testToken,
		Environment: "task",
		Protocol:    "responses",
		Model:       "gpt-x",
		Prompt:      "run echo ok",
		TimeoutSec:  60,
		poll:        time.Millisecond,
		grace:       time.Minute,
	}
}

func finished(reason, source string, exit *int, art artifact) execution {
	return execution{State: "terminated", Termination: &termination{Source: source, Reason: reason, ExitCode: exit}, Artifact: art}
}

type member struct {
	name     string
	typeflag byte
	body     []byte
	link     string
}

func archive(t *testing.T, members ...member) []byte {
	t.Helper()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	for _, m := range members {
		if err := tw.WriteHeader(&tar.Header{Name: m.name, Typeflag: m.typeflag, Mode: 0o644, Size: int64(len(m.body)), Linkname: m.link}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(m.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}

// goodArchive is a bundle shaped like the collector output: manifest, dirs, Pi event log.
func goodArchive(t *testing.T) []byte {
	t.Helper()
	return archive(t,
		member{name: "MANIFEST.json", typeflag: tar.TypeReg, body: []byte("{}")},
		member{name: "logs/", typeflag: tar.TypeDir},
		member{name: eventLogName, typeflag: tar.TypeReg, body: []byte(okEvents)},
	)
}

func tarFiles(t *testing.T, tgz []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name] = string(b)
	}
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestRunReportsVerifiedDelivery(t *testing.T) {
	art := goodArchive(t)
	f := &fakeCP{
		seq: []execution{
			{State: "running"},
			finished("exited", "wrapper", new(0), artifact{State: "unavailable", Reason: "not_collected"}),
			finished("exited", "wrapper", new(0), artifact{State: "available", SHA256: sha256Hex(art)}),
		},
		artifact: art,
	}
	rep, err := runAgainst(t, f, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if !rep.ok() || rep.Delivery.Text != "done" || rep.Record.ID != testID {
		t.Fatalf("want ok with assistant done, got %+v", rep)
	}
	if !strings.Contains(rep.Delivery.Status, sha256Hex(art)) {
		t.Fatalf("delivery status omits digest: %q", rep.Delivery.Status)
	}
	var out bytes.Buffer
	printReport(&out, rep)
	if strings.Contains(out.String(), testToken) {
		t.Fatal("report leaks the execution token")
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.posts != 1 || f.gets != 3 || f.cancels != 0 || f.calls != 5 {
		t.Fatalf("posts=%d gets=%d cancels=%d calls=%d; want 1,3,0,5 (no retry)", f.posts, f.gets, f.cancels, f.calls)
	}
	if len(f.key) != 32 || rep.Key != f.key {
		t.Fatalf("sent key %q, report key %q", f.key, rep.Key)
	}
	if f.req.Environment != "task" || f.req.Protocol != "responses" || f.req.Model != "gpt-x" ||
		f.req.PromptFile != promptPath || f.req.TimeoutSeconds != 60 || f.req.MaxRequests != maxRequests {
		t.Fatalf("request %+v", f.req)
	}
	if got := tarFiles(t, f.input)[promptPath]; got != "run echo ok" {
		t.Fatalf("input package prompt = %q", got)
	}
}

func TestRunReportsNonSuccessfulOutcomes(t *testing.T) {
	good := goodArchive(t)
	cases := []struct {
		name        string
		cancelAfter time.Duration
		seq         []execution
		expired     bool
		artSHA      string
		wantCancels int
		wantReason  string
		wantStatus  string
	}{
		{
			name:        "cancelled",
			cancelAfter: time.Nanosecond,
			seq:         []execution{finished("cancelled", "cp", nil, artifact{State: "unavailable", Reason: "cancelled"})},
			wantCancels: 1,
			wantReason:  "cancelled",
			wantStatus:  "not delivered",
		},
		{
			name:       "deadline exceeded",
			seq:        []execution{finished("deadline_exceeded", "kubelet", nil, artifact{State: "unavailable", Reason: "deadline_exceeded"})},
			wantReason: "deadline_exceeded",
			wantStatus: "not delivered",
		},
		{
			name:       "exit 0 without artifact is not success",
			seq:        []execution{finished("exited", "wrapper", new(0), artifact{State: "unavailable", Reason: "collect_failed"})},
			wantReason: "exited",
			wantStatus: "not delivered",
		},
		{
			name:       "artifact expired",
			seq:        []execution{finished("exited", "wrapper", new(0), artifact{State: "available", SHA256: sha256Hex(good)})},
			expired:    true,
			wantReason: "exited",
			wantStatus: "expired",
		},
		{
			name:       "record digest tampered",
			seq:        []execution{finished("exited", "wrapper", new(0), artifact{State: "available", SHA256: strings.Repeat("0", 64)})},
			artSHA:     sha256Hex(good),
			wantReason: "exited",
			wantStatus: "refused",
		},
		{
			name:       "digest tampered",
			seq:        []execution{finished("exited", "wrapper", new(0), artifact{State: "available", SHA256: sha256Hex(good)})},
			artSHA:     strings.Repeat("0", 64),
			wantReason: "exited",
			wantStatus: "refused",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCP{seq: tc.seq, artifact: good, expired: tc.expired, artSHA: tc.artSHA}
			cfg := testConfig()
			cfg.CancelAfter = tc.cancelAfter
			rep, err := runAgainst(t, f, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if rep.ok() {
				t.Fatalf("non-success reported ok: %+v", rep)
			}
			if got := rep.Record.Termination.Reason; got != tc.wantReason {
				t.Fatalf("termination reason %q, want %q", got, tc.wantReason)
			}
			if !strings.Contains(rep.Delivery.Status, tc.wantStatus) || rep.Delivery.Verified || rep.Delivery.HasText {
				t.Fatalf("delivery %+v, want status containing %q and not verified", rep.Delivery, tc.wantStatus)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.cancels != tc.wantCancels {
				t.Fatalf("cancels = %d, want %d", f.cancels, tc.wantCancels)
			}
		})
	}
}

func TestRunRejectsCredential(t *testing.T) {
	f := &fakeCP{seq: []execution{{State: "running"}}}
	cfg := testConfig()
	cfg.Token = "wrong-" + testToken
	rep, err := runAgainst(t, f, cfg)
	var ae *apiError
	if !errors.As(err, &ae) || ae.Status != http.StatusUnauthorized || ae.Code != "UNAUTHORIZED" {
		t.Fatalf("err = %v, want HTTP 401 UNAUTHORIZED", err)
	}
	if rep.Record != nil || strings.Contains(err.Error(), cfg.Token) {
		t.Fatalf("rejected run has record %+v or error leaks token: %v", rep.Record, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls != 1 {
		t.Fatalf("calls = %d, want 1 (no retry or polling after rejection)", f.calls)
	}
}

func TestRunStopsAtLocalPollBound(t *testing.T) {
	f := &fakeCP{seq: []execution{{State: "running"}}}
	cfg := testConfig()
	cfg.TimeoutSec, cfg.grace = 0, 0
	rep, err := runAgainst(t, f, cfg)
	if !errors.Is(err, errUnsettled) || rep.Record == nil || rep.Record.State != "accepted" || rep.ok() {
		t.Fatalf("err=%v record=%+v", err, rep.Record)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gets != 0 {
		t.Fatalf("polled %d times past the bound", f.gets)
	}
}

func TestArtifactDownloadIsBounded(t *testing.T) {
	f := &fakeCP{
		seq:      []execution{finished("exited", "wrapper", new(0), artifact{State: "available"})},
		artifact: make([]byte, maxArtifactBytes+1),
	}
	rep, err := runAgainst(t, f, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Delivery.Verified || !strings.HasPrefix(rep.Delivery.Status, "refused") {
		t.Fatalf("oversize artifact delivery = %+v", rep.Delivery)
	}
}

func TestReadEventLogRefusesUnsafeArchives(t *testing.T) {
	logMember := member{name: eventLogName, typeflag: tar.TypeReg, body: []byte(okEvents)}
	var bulk []member
	for i := range maxEntries {
		bulk = append(bulk, member{name: fmt.Sprintf("logs/f%d", i), typeflag: tar.TypeReg})
	}
	var fat []member
	for i := range 5 {
		fat = append(fat, member{name: fmt.Sprintf("logs/big%d", i), typeflag: tar.TypeReg, body: make([]byte, 7<<20)})
	}
	cases := []struct {
		name    string
		members []member
		ok      bool
	}{
		{"clean bundle", []member{logMember}, true},
		{"parent escape", []member{logMember, {name: "logs/../../x", typeflag: tar.TypeReg}}, false},
		{"absolute path", []member{logMember, {name: "/etc/x", typeflag: tar.TypeReg}}, false},
		{"symlink", []member{logMember, {name: "logs/link", typeflag: tar.TypeSymlink, link: "/etc/passwd"}}, false},
		{"hardlink", []member{logMember, {name: "logs/hl", typeflag: tar.TypeLink, link: eventLogName}}, false},
		{"entry count over bound", append([]member{logMember}, bulk...), false},
		{"member over bound", []member{{name: eventLogName, typeflag: tar.TypeReg, body: make([]byte, maxMemberBytes+1)}}, false},
		{"total over bound", append([]member{logMember}, fat...), false},
		{"event log missing", []member{{name: "MANIFEST.json", typeflag: tar.TypeReg}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readEventLog(archive(t, tc.members...))
			if (err == nil) != tc.ok {
				t.Fatalf("readEventLog err = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestLastAssistantTextFollowsFinalAssistantMessage(t *testing.T) {
	cases := []struct {
		name, log, want string
		has             bool
	}{
		{"final assistant text wins", okEvents, "done", true},
		{"final assistant only calls a tool", `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"first"}]}}
{"type":"message_end","message":{"role":"assistant","content":[{"type":"toolCall","id":"c1","name":"bash","arguments":{}}]}}
`, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, has, err := lastAssistantText([]byte(tc.log))
			if err != nil || got != tc.want || has != tc.has {
				t.Fatalf("got (%q, %v, %v), want (%q, %v, nil)", got, has, err, tc.want, tc.has)
			}
		})
	}
}

// The tool must stay standard-library only and must not depend on repository packages.
func TestToolImportsStdlibOnly(t *testing.T) {
	out, err := exec.Command("go", "list", "-f", `{{join .Deps " "}}`, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for _, dep := range strings.Fields(string(out)) {
		if first, _, _ := strings.Cut(dep, "/"); strings.Contains(first, ".") {
			t.Fatalf("non-standard dependency %s", dep)
		}
	}
}

func TestReadEventLogAllowsCollectorLimitsPlusManifest(t *testing.T) {
	t.Run("entries", func(t *testing.T) {
		members := []member{{name: eventLogName, typeflag: tar.TypeReg, body: []byte(okEvents)}}
		for i := 1; i < 2000; i++ {
			members = append(members, member{name: fmt.Sprintf("logs/f%d", i), typeflag: tar.TypeReg})
		}
		members = append(members, member{name: "MANIFEST.json", typeflag: tar.TypeReg, body: []byte("[]")})
		if _, err := readEventLog(archive(t, members...)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("bytes", func(t *testing.T) {
		members := []member{{name: eventLogName, typeflag: tar.TypeReg, body: []byte(okEvents)}}
		remaining := (32 << 20) - len(okEvents)
		for i := 0; remaining > 0; i++ {
			size := min(remaining, 8<<20)
			members = append(members, member{name: fmt.Sprintf("logs/f%d", i), typeflag: tar.TypeReg, body: make([]byte, size)})
			remaining -= size
		}
		members = append(members, member{name: "MANIFEST.json", typeflag: tar.TypeReg, body: []byte("[]")})
		if _, err := readEventLog(archive(t, members...)); err != nil {
			t.Fatal(err)
		}
	})
}
