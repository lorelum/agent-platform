package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/execution"
	"github.com/lorelum/agent-platform/internal/execution/environment"
)

const (
	envImage = "ghcr.io/tasks/env@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	rtImage  = "ghcr.io/platform/pi@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type fixedRegistry struct{}

func (fixedRegistry) Inspect(_ context.Context, ref string) (environment.Image, error) {
	return environment.Image{Reference: rtImage, OS: "linux", Architecture: "amd64"}, nil
}

type fixture struct {
	svc   *Service
	store *sqlite.Store
	dir   string
	clock *time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	store, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "cp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateFrameworkImage(t.Context(), &environment.FrameworkImage{Framework: "pi", Repository: "ghcr.io/platform/pi", Tag: "baseline-v3.0"}); err != nil {
		t.Fatal(err)
	}
	e := environment.Environment{Name: "task", Image: envImage, Dependencies: []environment.DependencyMapping{}}
	if err := store.SaveEnvironmentAdmission(t.Context(), e, environment.EnvironmentAdmission{Image: envImage, RuntimeImage: rtImage, Passed: true}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files, err := OpenFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })
	svc := New(store, files, environment.New(store, fixedRegistry{}, nil, "admission", []string{"ghcr.io/tasks/"}), nil)
	clock := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return clock }
	return &fixture{svc: svc, store: store, dir: dir, clock: &clock}
}

func goodRequest() Request {
	return Request{ExecutionCall: execution.ExecutionCall{Protocol: "responses", Model: "gpt-x", PromptFile: "inputs/prompt.md", TimeoutSeconds: 120}, Environment: "task", Protocols: []string{"responses", "chat"}, Models: []string{"gpt-x"}, MaxRequests: 100, MaxConcurrent: 2}
}

func tgz(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		body := entries[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func goodInput(t *testing.T) []byte {
	return tgz(t, map[string]string{"workspace/a.txt": "hello", "inputs/prompt.md": "do it"})
}

func fileCount(t *testing.T, dir string, kind Kind) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, string(kind)))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func rejectCode(err error) string {
	var r *RejectError
	if errors.As(err, &r) {
		return r.Code
	}
	return ""
}

func TestAcceptPinsDigestsAndIsIdempotent(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	input := goodInput(t)
	first, created, err := f.svc.Accept(ctx, "bench", "key-1", goodRequest(), input)
	if err != nil || !created {
		t.Fatalf("accept: %v created=%v", err, created)
	}
	if first.EnvironmentImage != envImage || first.RuntimeImage != rtImage || first.State != execution.ExecutionAccepted || first.InputBytes != int64(len(input)) {
		t.Fatalf("record: %+v", first)
	}
	if fileCount(t, f.dir, KindInput) != 1 {
		t.Fatal("input package not stored")
	}

	// 环境之后指向新 digest：已受理记录不变，同键同内容仍返回同一 execution。
	moved := environment.Environment{Name: "task", Image: strings.ReplaceAll(envImage, "1111", "2222"), Dependencies: []environment.DependencyMapping{}}
	if err := f.store.SaveEnvironmentAdmission(ctx, moved, environment.EnvironmentAdmission{Image: moved.Image, RuntimeImage: rtImage, Passed: true}); err != nil {
		t.Fatal(err)
	}
	reordered := goodRequest()
	reordered.Protocols = []string{"chat", "responses", "chat"}
	again, created, err := f.svc.Accept(ctx, "bench", "key-1", reordered, input)
	if err != nil || created || again.ID != first.ID || again.EnvironmentImage != envImage {
		t.Fatalf("replay: %+v created=%v err=%v", again, created, err)
	}
	if fileCount(t, f.dir, KindInput) != 1 {
		t.Fatal("replay stored a second input package")
	}

	changed := goodRequest()
	changed.MaxRequests++
	if _, _, err := f.svc.Accept(ctx, "bench", "key-1", changed, input); !errors.Is(err, execution.ErrIdempotencyConflict) {
		t.Fatalf("changed request: %v", err)
	}
	if _, _, err := f.svc.Accept(ctx, "bench", "key-1", goodRequest(), tgz(t, map[string]string{"workspace/b": "x", "inputs/prompt.md": "do it"})); !errors.Is(err, execution.ErrIdempotencyConflict) {
		t.Fatalf("changed input: %v", err)
	}
	if fileCount(t, f.dir, KindInput) != 1 {
		t.Fatal("conflicting request left an input package behind")
	}
}

func TestAcceptRejectsWithDistinguishableCodes(t *testing.T) {
	f := newFixture(t)
	manyEntries := map[string]string{}
	for i := range 5001 {
		manyEntries[fmt.Sprintf("workspace/f%d", i)] = ""
	}
	cases := []struct {
		name  string
		mod   func(*Request)
		input []byte
		code  string
	}{
		{"protocol", func(r *Request) { r.Protocols = []string{"completions"} }, nil, CodeProtocolNotAllowed},
		{"no protocol", func(r *Request) { r.Protocols = nil }, nil, CodeProtocolNotAllowed},
		{"model name", func(r *Request) { r.Models = []string{"bad model!"} }, nil, CodeModelNotAllowed},
		{"too many models", func(r *Request) {
			r.Models = nil
			for i := range MaxModels + 1 {
				r.Models = append(r.Models, fmt.Sprintf("m%d", i))
			}
		}, nil, CodeModelNotAllowed},
		{"requests", func(r *Request) { r.MaxRequests = MaxRequestsPerExecution + 1 }, nil, CodeRequestLimitExceeded},
		{"requests zero", func(r *Request) { r.MaxRequests = 0 }, nil, CodeRequestLimitExceeded},
		{"concurrency", func(r *Request) { r.MaxConcurrent = MaxConcurrentPerExecution + 1 }, nil, CodeConcurrencyLimitExceeded},
		{"path escape", nil, tgz(t, map[string]string{"workspace/../../etc/x": "x"}), CodeInputPathInvalid},
		{"top dir", nil, tgz(t, map[string]string{"etc/passwd": "x"}), CodeInputPathInvalid},
		{"entries", nil, tgz(t, manyEntries), CodeInputTooManyEntries},
		{"not an archive", nil, []byte("plain text"), CodeInputInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := goodRequest()
			if tc.mod != nil {
				tc.mod(&req)
			}
			input := tc.input
			if input == nil {
				input = goodInput(t)
			}
			_, _, err := f.svc.Accept(t.Context(), "bench", "k-"+tc.name, req, input)
			if got := rejectCode(err); got != tc.code {
				t.Fatalf("code=%q want %q (err=%v)", got, tc.code, err)
			}
		})
	}
	if n := fileCount(t, f.dir, KindInput); n != 0 {
		t.Fatalf("%d input files left by rejected requests", n)
	}
	if active, used, err := f.store.ExecutionAccounting(t.Context()); err != nil || active != 0 || used != 0 {
		t.Fatalf("rejected requests changed accounting: %d %d %v", active, used, err)
	}
}

func TestAcceptRejectsOversizedInputFile(t *testing.T) {
	f := newFixture(t)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	const size = 65 << 20 // 超过单文件 64 MiB 上限；零填充压缩后很小
	if err := tw.WriteHeader(&tar.Header{Name: "workspace/big", Mode: 0o644, Size: size, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(tw, zeroReader{}, size); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()
	_ = gz.Close()
	_, _, err := f.svc.Accept(t.Context(), "bench", "big", goodRequest(), buf.Bytes())
	if rejectCode(err) != CodeInputTooLarge {
		t.Fatalf("err=%v", err)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestAcceptRequiresAdmittedEnvironment(t *testing.T) {
	f := newFixture(t)
	req := goodRequest()
	req.Environment = "unknown"
	_, _, err := f.svc.Accept(t.Context(), "bench", "k1", req, goodInput(t))
	var adm *environment.AdmissionError
	if !errors.As(err, &adm) || adm.Code != "ENVIRONMENT_NOT_ADMITTED" {
		t.Fatalf("unregistered: %v", err)
	}
	// 新运行时 digest 尚未对该环境准入。
	other := environment.Environment{Name: "task", Image: envImage, Dependencies: []environment.DependencyMapping{}}
	if err := f.store.SaveEnvironmentAdmission(t.Context(), other, environment.EnvironmentAdmission{Image: envImage, RuntimeImage: rtImage, Passed: false, Reason: "ENVIRONMENT_PI_UNAVAILABLE"}); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.svc.Accept(t.Context(), "bench", "k2", goodRequest(), goodInput(t))
	if !errors.As(err, &adm) || adm.Code != "ENVIRONMENT_NOT_ADMITTED" {
		t.Fatalf("failed admission: %v", err)
	}
}

func TestAcceptConcurrencyLimitRejectsWithoutQueueingOrLeaks(t *testing.T) {
	f := newFixture(t)
	for i := range MaxActiveExecutions {
		if _, _, err := f.svc.Accept(t.Context(), "bench", fmt.Sprintf("k%d", i), goodRequest(), goodInput(t)); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := f.svc.Accept(t.Context(), "bench", "overflow", goodRequest(), goodInput(t))
	if !errors.Is(err, execution.ErrConcurrencyFull) {
		t.Fatalf("overflow: %v", err)
	}
	if n := fileCount(t, f.dir, KindInput); n != MaxActiveExecutions {
		t.Fatalf("input files=%d", n)
	}
	// 取消意图不释放并发名额，确认终止后才释放。
	if _, err := f.svc.Cancel(t.Context(), "bench", mustFind(t, f, "k0").ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Accept(t.Context(), "bench", "overflow", goodRequest(), goodInput(t)); !errors.Is(err, execution.ErrConcurrencyFull) {
		t.Fatalf("intent released capacity: %v", err)
	}
	if _, _, err := f.svc.Terminate(t.Context(), mustFind(t, f, "k0").ID, execution.Termination{Source: "cp", Reason: "cancelled"}, "cancelled"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Accept(t.Context(), "bench", "overflow", goodRequest(), goodInput(t)); err != nil {
		t.Fatalf("after cancel: %v", err)
	}
}

func mustFind(t *testing.T, f *fixture, key string) execution.Execution {
	t.Helper()
	e, err := f.store.FindExecutionByKey(t.Context(), "bench", key)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestCancelNeverRewritesTerminationFact(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	a, _, err := f.svc.Accept(ctx, "bench", "a", goodRequest(), goodInput(t))
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := f.svc.Cancel(ctx, "bench", a.ID)
	if err != nil || cancelled.State != execution.ExecutionAccepted || cancelled.Termination != nil || cancelled.CancelRequestedAt == "" {
		t.Fatalf("cancel: %+v %v", cancelled, err)
	}
	again, err := f.svc.Cancel(ctx, "bench", a.ID)
	if err != nil || again.Termination != nil || again.CancelRequestedAt != cancelled.CancelRequestedAt {
		t.Fatalf("repeat cancel: %+v %v", again, err)
	}
	// 取消只是意图，之后确认的自然完成仍是 kubelet 原始事实。
	exit := 0
	late, applied, err := f.svc.Terminate(ctx, a.ID, execution.Termination{Source: "kubelet", Reason: "exited", ExitCode: &exit}, "")
	if err != nil || !applied || late.Termination.Reason != "exited" || late.CancelRequestedAt != cancelled.CancelRequestedAt {
		t.Fatalf("late completion: applied=%v %+v %v", applied, late.Termination, err)
	}

	// 完成先到，随后取消：保持 kubelet 事实，且取消不把产物标为 cancelled。
	b, _, err := f.svc.Accept(ctx, "bench", "b", goodRequest(), goodInput(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, applied, err := f.svc.Terminate(ctx, b.ID, execution.Termination{Source: "kubelet", Reason: "exited", ExitCode: &exit}, ""); err != nil || !applied {
		t.Fatal(err)
	}
	got, err := f.svc.Cancel(ctx, "bench", b.ID)
	if err != nil || got.Termination.Source != "kubelet" || got.Termination.Reason != "exited" || got.Artifact.Reason != execution.ArtifactNotCollected || got.CancelRequestedAt != "" {
		t.Fatalf("cancel after completion: %+v %v", got, err)
	}
	if _, err := f.svc.Cancel(ctx, "someone-else", b.ID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("cross-caller cancel: %v", err)
	}
}

func TestTerminateValidatesFacts(t *testing.T) {
	f := newFixture(t)
	a, _, err := f.svc.Accept(t.Context(), "bench", "a", goodRequest(), goodInput(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []execution.Termination{
		{Source: "kubelet", Reason: "success"},
		{Source: "kubelet", Reason: "authorization_lost"},
		{Source: "wrapper", Reason: "pod_lost"},
		{Source: "operator", Reason: "exited"},
	} {
		if _, _, err := f.svc.Terminate(t.Context(), a.ID, tc, ""); err == nil {
			t.Fatalf("accepted %+v", tc)
		}
	}
	if got, _ := f.svc.Get(t.Context(), "bench", a.ID); got.State != execution.ExecutionAccepted {
		t.Fatalf("invalid facts changed state: %+v", got)
	}
	if _, applied, err := f.svc.Terminate(t.Context(), a.ID, execution.Termination{Source: "cp", Reason: "authorization_lost"}, "authorization_lost"); err != nil || !applied {
		t.Fatalf("authorization_lost: %v", err)
	}
}

func TestArtifactLifecycle(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	e, _, err := f.svc.Accept(ctx, "bench", "a", goodRequest(), goodInput(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.OpenArtifact(ctx, "bench", e.ID); rejectCode(err) != CodeArtifactNotReady {
		t.Fatalf("not collected: %v", err)
	}
	exit := 0
	if _, _, err := f.svc.Terminate(ctx, e.ID, execution.Termination{Source: "kubelet", Reason: "exited", ExitCode: &exit}, ""); err != nil {
		t.Fatal(err)
	}

	// 写入失败（超出预留）：不留文件，记账与预留保持，收集仍可得出结论。
	_, before, _ := f.store.ExecutionAccounting(ctx)
	if err := f.svc.PutArtifact(ctx, e.ID, io.LimitReader(zeroReader{}, ReservedArtifactBytes+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized artifact: %v", err)
	}
	if _, after, _ := f.store.ExecutionAccounting(ctx); after != before || fileCount(t, f.dir, KindArtifact) != 0 {
		t.Fatalf("failed write changed state: used %d->%d files=%d", before, after, fileCount(t, f.dir, KindArtifact))
	}

	payload := []byte("artifact bytes")
	if err := f.svc.PutArtifact(ctx, e.ID, bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	file, got, err := f.svc.OpenArtifact(ctx, "bench", e.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(file)
	file.Close()
	if !bytes.Equal(body, payload) || got.Artifact.Bytes != int64(len(payload)) || got.Artifact.State != execution.ArtifactAvailable || got.Artifact.SHA256 == "" {
		t.Fatalf("retrieve: %q %+v", body, got.Artifact)
	}
	// 第二次写入不能覆盖已可用的产物。
	if err := f.svc.PutArtifact(ctx, e.ID, strings.NewReader("overwrite")); err == nil {
		t.Fatal("artifact overwritten")
	}
	if file, _, err = f.svc.OpenArtifact(ctx, "bench", e.ID); err != nil {
		t.Fatal(err)
	} else if b, _ := io.ReadAll(file); !bytes.Equal(b, payload) {
		t.Fatalf("artifact changed: %q", b)
	}

	// 任务退出 0 也可以没有产物：不可用与终止事实互相独立，原因可区分。
	for i, reason := range []string{"collect_failed", "pod_lost", "deadline_exceeded"} {
		x, _, err := f.svc.Accept(ctx, "bench", fmt.Sprintf("u%d", i), goodRequest(), goodInput(t))
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.svc.Terminate(ctx, x.ID, execution.Termination{Source: "wrapper", Reason: "exited", ExitCode: &exit}, ""); err != nil {
			t.Fatal(err)
		}
		if err := f.svc.FailArtifact(ctx, x.ID, reason); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.svc.OpenArtifact(ctx, "bench", x.ID); rejectCode(err) != CodeArtifactUnavailable || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s: %v", reason, err)
		}
	}
}

func TestCleanupAppliesIndependentRetention(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	e, _, err := f.svc.Accept(ctx, "bench", "a", goodRequest(), goodInput(t))
	if err != nil {
		t.Fatal(err)
	}
	exit := 0
	if _, _, err := f.svc.Terminate(ctx, e.ID, execution.Termination{Source: "kubelet", Reason: "exited", ExitCode: &exit}, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.PutArtifact(ctx, e.ID, strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	// 另一个仍在运行的 execution 不受清理影响。
	running, _, err := f.svc.Accept(ctx, "bench", "run", goodRequest(), goodInput(t))
	if err != nil {
		t.Fatal(err)
	}

	*f.clock = f.clock.Add(ArtifactRetention - time.Minute)
	if err := f.svc.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.OpenArtifact(ctx, "bench", e.ID); err != nil {
		t.Fatalf("artifact removed before its retention: %v", err)
	}

	*f.clock = f.clock.Add(2 * time.Minute)
	if err := f.svc.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.OpenArtifact(ctx, "bench", e.ID); rejectCode(err) != CodeArtifactExpired {
		t.Fatalf("after artifact retention: %v", err)
	}
	got, err := f.svc.Get(ctx, "bench", e.ID)
	if err != nil || got.Termination == nil || got.Artifact.State != execution.ArtifactExpired || got.Artifact.Reason != "retention_elapsed" {
		t.Fatalf("record must outlive artifact: %+v %v", got, err)
	}
	if fileCount(t, f.dir, KindArtifact) != 0 || fileCount(t, f.dir, KindInput) != 1 {
		t.Fatalf("files: artifacts=%d inputs=%d (only the running execution keeps its input)", fileCount(t, f.dir, KindArtifact), fileCount(t, f.dir, KindInput))
	}
	// 过期后的重复请求仍在记录期内：返回同一 execution，不重跑。
	if again, created, err := f.svc.Accept(ctx, "bench", "a", goodRequest(), goodInput(t)); err != nil || created || again.ID != e.ID {
		t.Fatalf("replay after artifact expiry: %+v created=%v err=%v", again, created, err)
	}

	*f.clock = f.clock.Add(RecordRetention)
	if err := f.svc.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Get(ctx, "bench", e.ID); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("record after retention: %v", err)
	}
	if _, err := f.svc.Get(ctx, "bench", running.ID); err != nil {
		t.Fatalf("running execution must never be cleaned: %v", err)
	}
	// 记录过期后幂等键失效：同键是新请求。
	if again, created, err := f.svc.Accept(ctx, "bench", "a", goodRequest(), goodInput(t)); err != nil || !created || again.ID == e.ID {
		t.Fatalf("key after record retention: %+v created=%v err=%v", again, created, err)
	}
}

func TestAcceptConcurrentSameKeyAllReturnTheExecution(t *testing.T) {
	f := newFixture(t)
	input := goodInput(t)
	const n = 16
	type result struct {
		e       execution.Execution
		created bool
		err     error
	}
	results := make(chan result, n)
	for range n {
		go func() {
			e, created, err := f.svc.Accept(t.Context(), "bench", "same", goodRequest(), input)
			results <- result{e, created, err}
		}()
	}
	var id string
	created := 0
	for range n {
		r := <-results
		if r.err != nil || r.e.ID == "" {
			t.Fatalf("concurrent replay must return the existing execution: %+v err=%v", r.e, r.err)
		}
		if id == "" {
			id = r.e.ID
		}
		if r.e.ID != id {
			t.Fatalf("different executions for one key: %s vs %s", r.e.ID, id)
		}
		if r.created {
			created++
		}
	}
	if created != 1 || fileCount(t, f.dir, KindInput) != 1 {
		t.Fatalf("created=%d input files=%d", created, fileCount(t, f.dir, KindInput))
	}
}

func terminateAtClock(t *testing.T, f *fixture, id string) {
	t.Helper()
	exit := 0
	at := execution.FormatTime(*f.clock)
	if _, _, err := f.svc.Terminate(t.Context(), id, execution.Termination{At: at, Source: "kubelet", Reason: "exited", ExitCode: &exit}, ""); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupEndsUncollectedArtifactAndLatePutLoses(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	e, _, err := f.svc.Accept(ctx, "bench", "a", goodRequest(), goodInput(t))
	if err != nil {
		t.Fatal(err)
	}
	terminateAtClock(t, f, e.ID)
	*f.clock = f.clock.Add(ArtifactRetention + time.Minute)
	if err := f.svc.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := f.svc.Get(ctx, "bench", e.ID)
	if err != nil || got.Artifact.State != execution.ArtifactUnavailable || got.Artifact.Reason != "collection_timeout" {
		t.Fatalf("uncollected artifact must end with an explicit reason: %+v %v", got.Artifact, err)
	}
	if _, used, err := f.store.ExecutionAccounting(ctx); err != nil || used != 0 {
		t.Fatalf("reservation and input must be released: used=%d %v", used, err)
	}
	if err := f.svc.PutArtifact(ctx, e.ID, strings.NewReader("late")); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("late publish: %v", err)
	}
	if n := fileCount(t, f.dir, KindArtifact); n != 0 {
		t.Fatalf("late publish left %d artifact files", n)
	}
	if _, _, err := f.svc.OpenArtifact(ctx, "bench", e.ID); rejectCode(err) != CodeArtifactUnavailable || !strings.Contains(err.Error(), "collection_timeout") {
		t.Fatalf("open: %v", err)
	}
}

func TestCleanupRacingPutArtifactKeepsFilesAndRecordsConsistent(t *testing.T) {
	for i := range 25 {
		f := newFixture(t)
		ctx := t.Context()
		e, _, err := f.svc.Accept(ctx, "bench", "a", goodRequest(), goodInput(t))
		if err != nil {
			t.Fatal(err)
		}
		terminateAtClock(t, f, e.ID)
		*f.clock = f.clock.Add(ArtifactRetention + time.Minute)
		done := make(chan struct{}, 2)
		go func() { _ = f.svc.PutArtifact(ctx, e.ID, strings.NewReader("payload")); done <- struct{}{} }()
		go func() {
			if err := f.svc.Cleanup(ctx); err != nil {
				t.Error(err)
			}
			done <- struct{}{}
		}()
		<-done
		<-done
		got, err := f.svc.Get(ctx, "bench", e.ID)
		if err != nil {
			t.Fatal(err)
		}
		files := fileCount(t, f.dir, KindArtifact)
		if (got.Artifact.State == execution.ArtifactAvailable) != (files == 1) || files > 1 {
			t.Fatalf("iteration %d: artifact %+v but %d artifact files", i, got.Artifact, files)
		}
	}
}

func writeOrphan(t *testing.T, f *fixture, kind Kind, id string) {
	t.Helper()
	if _, _, err := f.svc.files.Put(kind, id, strings.NewReader("orphan"), 1<<20); err != nil {
		t.Fatal(err)
	}
}

func onDisk(f *fixture, kind Kind, id string) bool {
	_, err := os.Stat(filepath.Join(f.dir, string(kind), id+".tgz"))
	return err == nil
}

// 重启时没有旧进程的活跃写入者：无 DB 引用的文件即使刚写下（mtime 很新）也必须在提供服务前清掉，
// 否则反复崩溃/重启会堆积未记账字节、绕过容量。
func TestRecoverRemovesFreshCrashResidueBeforeServing(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	live, _, err := f.svc.Accept(ctx, "bench", "live", goodRequest(), goodInput(t))
	if err != nil {
		t.Fatal(err)
	}
	_, usedBefore, _ := f.store.ExecutionAccounting(ctx)
	for cycle := range 3 {
		writeOrphan(t, f, KindInput, fmt.Sprintf("exe-crashed-%d", cycle))
		writeOrphan(t, f, KindArtifact, live.ID) // 写完未来得及标记可用
		restarted := New(f.store, f.svc.files, f.svc.environments, nil)
		if err := restarted.Recover(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if fileCount(t, f.dir, KindInput) != 1 || !onDisk(f, KindInput, live.ID) || fileCount(t, f.dir, KindArtifact) != 0 {
		t.Fatalf("residue left: inputs=%d artifacts=%d", fileCount(t, f.dir, KindInput), fileCount(t, f.dir, KindArtifact))
	}
	if _, used, err := f.store.ExecutionAccounting(ctx); err != nil || used != usedBefore {
		t.Fatalf("accounting changed: %d -> %d %v", usedBefore, used, err)
	}
}

// 运行期靠明确的写入登记保护活跃写入者，而不是文件年龄：登记期间保留，结束后无引用才回收。
func TestCleanupSkipsRegisteredWritersOnly(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	release, ok := f.svc.beginWrite(KindInput, "exe-writing")
	if !ok {
		t.Fatal("first registration must succeed")
	}
	if _, dup := f.svc.beginWrite(KindInput, "exe-writing"); dup {
		t.Fatal("duplicate registration must be rejected")
	}
	writeOrphan(t, f, KindInput, "exe-writing")
	writeOrphan(t, f, KindInput, "exe-orphan")
	if err := f.svc.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if !onDisk(f, KindInput, "exe-writing") || onDisk(f, KindInput, "exe-orphan") {
		t.Fatal("registered writer must survive and unregistered orphan must go")
	}
	release()
	if err := f.svc.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if onDisk(f, KindInput, "exe-writing") {
		t.Fatal("finished unreferenced write must be reclaimed")
	}
}

type gateRegistry struct {
	calls          atomic.Int32
	entered, allow chan struct{}
}

func (g *gateRegistry) Inspect(context.Context, string) (environment.Image, error) {
	if g.calls.Add(1) == 1 {
		close(g.entered)
		<-g.allow
	}
	return environment.Image{Reference: rtImage, OS: "linux", Architecture: "amd64"}, nil
}

// A 通过重放查找后停在环境解析；B 同键先登记并占满名额。A 之后被预检拒绝时，已登记的结果优先，
// 内容不同则仍是 409。
func TestRegisteredKeyWinsOverAdmissionRejection(t *testing.T) {
	cases := []struct {
		name     string
		capacity func(inputLen int64) int64
		active   int
		change   func(*Request)
		conflict bool
	}{
		{"concurrency full", func(int64) int64 { return 1 << 30 }, 1, nil, false},
		{"storage full", func(n int64) int64 { return n + ReservedArtifactBytes }, 10, nil, false},
		{"concurrency full different content", func(int64) int64 { return 1 << 30 }, 1, func(r *Request) { r.MaxRequests++ }, true},
		{"storage full different content", func(n int64) int64 { return n + ReservedArtifactBytes }, 10, func(r *Request) { r.MaxRequests++ }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			in := goodInput(t)
			f.svc.adm = execution.ExecutionAdmission{MaxActive: tc.active, CapacityBytes: tc.capacity(int64(len(in)))}
			gate := &gateRegistry{entered: make(chan struct{}), allow: make(chan struct{})}
			f.svc.environments = environment.New(f.store, gate, nil, "admission", []string{"ghcr.io/tasks/"})
			reqA := goodRequest()
			if tc.change != nil {
				tc.change(&reqA)
			}
			type result struct {
				e   execution.Execution
				err error
			}
			a := make(chan result, 1)
			go func() {
				e, _, err := f.svc.Accept(t.Context(), "bench", "k", reqA, in)
				a <- result{e, err}
			}()
			<-gate.entered
			winner, created, err := f.svc.Accept(t.Context(), "bench", "k", goodRequest(), in)
			if err != nil || !created {
				t.Fatalf("winner: %v created=%v", err, created)
			}
			close(gate.allow)
			r := <-a
			if tc.conflict {
				if !errors.Is(r.err, execution.ErrIdempotencyConflict) {
					t.Fatalf("different content must stay 409, got %v", r.err)
				}
				return
			}
			if r.err != nil || r.e.ID != winner.ID {
				t.Fatalf("registered result must win: %+v err=%v", r.e, r.err)
			}
		})
	}
}

func TestRejectedAcceptWritesNothingToTheVolume(t *testing.T) {
	for name, adm := range map[string]execution.ExecutionAdmission{
		"capacity":    {MaxActive: 10, CapacityBytes: 1000},
		"concurrency": {MaxActive: 0, CapacityBytes: 1 << 30},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.svc.adm = adm
			// 把 inputs 目录换成普通文件：任何写入都会以路径错误失败，因此拒绝若来自预检就证明没有尝试落盘。
			if err := os.RemoveAll(filepath.Join(f.dir, "inputs")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.dir, "inputs"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, err := f.svc.Accept(t.Context(), "bench", "k", goodRequest(), goodInput(t))
			if !errors.Is(err, execution.ErrStorageFull) && !errors.Is(err, execution.ErrConcurrencyFull) {
				t.Fatalf("want an admission rejection before any write, got %v", err)
			}
		})
	}
}

// 读到一半阻塞的 reader：文件已创建，写入者尚未标记可用。
type blockingReader struct {
	started, allow chan struct{}
	done           bool
}

func (b *blockingReader) Read(p []byte) (int, error) {
	if b.done {
		return 0, io.EOF
	}
	close(b.started)
	<-b.allow
	b.done = true
	return copy(p, "owner payload"), nil
}

// 同 id 的重复写入者必须被原子拒绝，且不能释放持有者的保护：持有者阻塞期间清理不得删它的文件，
// 恢复后标记可用的产物必须真实存在。
func TestDuplicateArtifactWriterCannotUnregisterOwner(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	e, _, err := f.svc.Accept(ctx, "bench", "a", goodRequest(), goodInput(t))
	if err != nil {
		t.Fatal(err)
	}
	terminateAtClock(t, f, e.ID)

	owner := &blockingReader{started: make(chan struct{}), allow: make(chan struct{})}
	ownerErr := make(chan error, 1)
	go func() { ownerErr <- f.svc.PutArtifact(ctx, e.ID, owner) }()
	<-owner.started

	if err := f.svc.PutArtifact(ctx, e.ID, strings.NewReader("intruder")); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("duplicate writer: %v", err)
	}
	if err := f.svc.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if !onDisk(f, KindArtifact, e.ID) {
		t.Fatal("cleanup deleted the live owner's file")
	}

	close(owner.allow)
	if err := <-ownerErr; err != nil {
		t.Fatal(err)
	}
	file, _, err := f.svc.OpenArtifact(ctx, "bench", e.ID)
	if err != nil {
		t.Fatalf("available artifact must be readable: %v", err)
	}
	defer file.Close()
	if body, _ := io.ReadAll(file); string(body) != "owner payload" {
		t.Fatalf("body=%q", body)
	}
}

func TestAcceptAdmissionWaitIsCancelable(t *testing.T) {
	f := newFixture(t)
	f.svc.admission <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, _, err := f.svc.Accept(ctx, "bench", "waiting", goodRequest(), goodInput(t))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admission wait: %v", err)
	}
	if active, used, err := f.store.ExecutionAccounting(t.Context()); err != nil || active != 0 || used != 0 {
		t.Fatalf("canceled wait changed accounting: active=%d used=%d err=%v", active, used, err)
	}
	if fileCount(t, f.dir, KindInput) != 0 {
		t.Fatal("canceled wait wrote input")
	}
	<-f.svc.admission
	if _, created, err := f.svc.Accept(t.Context(), "bench", "waiting", goodRequest(), goodInput(t)); err != nil || !created {
		t.Fatalf("retry after canceled wait: created=%v err=%v", created, err)
	}
}

func TestInputWriteFailureReleasesAdmission(t *testing.T) {
	f := newFixture(t)
	input := goodInput(t)
	f.svc.adm = execution.ExecutionAdmission{MaxActive: 1, CapacityBytes: int64(len(input)) + ReservedArtifactBytes}
	inputs := filepath.Join(f.dir, string(KindInput))
	if err := os.Remove(inputs); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inputs, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.Accept(t.Context(), "bench", "retry", goodRequest(), input); err == nil {
		t.Fatal("input write unexpectedly succeeded")
	}
	if err := os.Remove(inputs); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(inputs, 0o750); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, created, err := f.svc.Accept(ctx, "bench", "retry", goodRequest(), input); err != nil || !created {
		t.Fatalf("retry after write failure: created=%v err=%v", created, err)
	}
}
