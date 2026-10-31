package httpapi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"github.com/lorelum/agent-platform/internal/execution"
	taskenv "github.com/lorelum/agent-platform/internal/execution/environment"
	"github.com/lorelum/agent-platform/internal/execution/service"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

const (
	execToken = "execution-token-0123456789abcdef-0123456789"
	execImage = "ghcr.io/tasks/env@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	execRT    = "ghcr.io/platform/pi@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func newExecutionServer(t *testing.T) (*Server, http.Handler) {
	t.Helper()
	s := newTestServer(t, "admin-token")
	s.cfg.ExecutionToken, s.cfg.ExecutionCallerID = execToken, "benchmark"
	ctx := context.Background()
	if err := fixtureStore(s).CreateFrameworkImage(ctx, &taskenv.FrameworkImage{Framework: "pi", Repository: "ghcr.io/platform/pi", Tag: "baseline-v3.0"}); err != nil {
		t.Fatal(err)
	}
	e := taskenv.Environment{Name: "task", Image: execImage, Dependencies: []taskenv.DependencyMapping{}}
	if err := fixtureStore(s).SaveEnvironmentAdmission(ctx, e, taskenv.EnvironmentAdmission{Image: execImage, RuntimeImage: execRT, Passed: true}); err != nil {
		t.Fatal(err)
	}
	envs := taskenv.New(fixtureStore(s), admissionRegistryFunc(func(context.Context, string) (taskenv.Image, error) {
		return taskenv.Image{Reference: execRT, OS: "linux", Architecture: "amd64"}, nil
	}), nil, "admission", []string{"ghcr.io/tasks/"})
	files, err := service.OpenFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })
	s.SetExecutionService(service.New(fixtureStore(s), files, envs, nil))
	// 此 fixture 未装配编排依赖；直接挂载操作本体以覆盖受理契约。
	mux := http.NewServeMux()
	mux.Handle("POST /v1/executions", s.requireExecutionAuth(http.HandlerFunc(s.startExecution)))
	mux.Handle("/", s.Handler())
	return s, mux
}

func inputTgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if _, ok := files["inputs/prompt.md"]; !ok {
		files["inputs/prompt.md"] = "do it"
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func startBody(t *testing.T, request string, input []byte) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part := func(name string, content []byte) {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, name, name))
		w, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(content)
	}
	part("request", []byte(request))
	part("input", input)
	_ = mw.Close()
	return &body, mw.FormDataContentType()
}

func goodStart(environment string) string {
	return fmt.Sprintf(`{"environment":%q,"protocols":["responses"],"models":["gpt-x"],"maxRequests":50,"maxConcurrent":2,"protocol":"responses","model":"gpt-x","promptFile":"inputs/prompt.md","timeoutSeconds":120}`, environment)
}

func execDo(t *testing.T, h http.Handler, method, path, token, key string, body *bytes.Buffer, ctype string) *httptest.ResponseRecorder {
	t.Helper()
	if body == nil {
		body = &bytes.Buffer{}
	}
	req := httptest.NewRequest(method, path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func startExec(t *testing.T, h http.Handler, token, key, request string, input []byte) *httptest.ResponseRecorder {
	t.Helper()
	body, ctype := startBody(t, request, input)
	return execDo(t, h, "POST", "/v1/executions", token, key, body, ctype)
}

func decodeView(t *testing.T, rec *httptest.ResponseRecorder) executionView {
	t.Helper()
	var v executionView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode view: %v body=%s", err, rec.Body.String())
	}
	return v
}

func TestExecutionCredentialIsolation(t *testing.T) {
	s, h := newExecutionServer(t)
	input := inputTgz(t, map[string]string{"workspace/a": "x"})

	// 执行凭据不能调用管理 API；管理凭据与无效凭据不能调用执行 API。
	for _, path := range []string{"/v1/containers", "/v1/environments", "/v1/gateway/config"} {
		if rec := execDo(t, h, "GET", path, execToken, "", nil, ""); rec.Code != 401 || decodeError(t, rec).Error.Code != "UNAUTHORIZED" {
			t.Fatalf("execution credential on %s: %d", path, rec.Code)
		}
	}
	for name, token := range map[string]string{"management": "admin-token", "invalid": "nope", "none": ""} {
		for _, call := range []struct{ method, path string }{{"GET", "/v1/executions/exe-x"}, {"POST", "/v1/executions/exe-x/cancel"}, {"GET", "/v1/executions/exe-x/artifact"}} {
			if rec := execDo(t, h, call.method, call.path, token, "", nil, ""); rec.Code != 401 || decodeError(t, rec).Error.Code != "UNAUTHORIZED" {
				t.Fatalf("%s credential on %s %s: %d", name, call.method, call.path, rec.Code)
			}
		}
		if rec := startExec(t, h, token, "k", goodStart("task"), input); rec.Code != 401 {
			t.Fatalf("%s credential on start: %d", name, rec.Code)
		}
	}

	// 管理凭据的使用不改变幂等作用域：它被拒绝，执行凭据下的同键请求仍是同一 execution。
	first := startExec(t, h, execToken, "scope", goodStart("task"), input)
	if first.Code != 202 {
		t.Fatalf("start: %d %s", first.Code, first.Body.String())
	}
	if rec := startExec(t, h, "admin-token", "scope", goodStart("task"), input); rec.Code != 401 {
		t.Fatalf("management start: %d", rec.Code)
	}
	again := startExec(t, h, execToken, "scope", goodStart("task"), input)
	if again.Code != 200 || decodeView(t, again).ID != decodeView(t, first).ID {
		t.Fatalf("replay: %d %s", again.Code, again.Body.String())
	}
	stored, err := fixtureStore(s).GetExecution(t.Context(), "benchmark", decodeView(t, first).ID)
	if err != nil || stored.CallerID != "benchmark" {
		t.Fatalf("scope must be the configured caller id: %+v %v", stored, err)
	}

	// 未配置执行凭据：执行 API 全部 401（fail-closed），管理 API 不受影响。
	s.cfg.ExecutionToken, s.cfg.ExecutionCallerID = "", ""
	if rec := execDo(t, h, "GET", "/v1/executions/"+stored.ID, execToken, "", nil, ""); rec.Code != 401 {
		t.Fatalf("unconfigured: %d", rec.Code)
	}
	if rec := execDo(t, h, "GET", "/v1/environments", "admin-token", "", nil, ""); rec.Code != 200 {
		t.Fatalf("management API: %d", rec.Code)
	}
}

func TestStartExecutionMissingOrchestrationReturns503(t *testing.T) {
	s, _ := newExecutionServer(t)
	body, ctype := startBody(t, goodStart("task"), inputTgz(t, map[string]string{"workspace/a": "x"}))
	rec := execDo(t, s.Handler(), "POST", "/v1/executions", execToken, "k", body, ctype)
	if rec.Code != 503 || decodeError(t, rec).Error.Code != "EXECUTION_UNAVAILABLE" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if active, _, err := fixtureStore(s).ExecutionAccounting(t.Context()); err != nil || active != 0 {
		t.Fatalf("unavailable start created a record: %d %v", active, err)
	}
	// 凭据校验先于未接线判断。
	body, ctype = startBody(t, goodStart("task"), nil)
	if rec := execDo(t, s.Handler(), "POST", "/v1/executions", "wrong", "k", body, ctype); rec.Code != 401 {
		t.Fatalf("unauthenticated start: %d", rec.Code)
	}
}

func TestStartExecutionContract(t *testing.T) {
	_, h := newExecutionServer(t)
	input := inputTgz(t, map[string]string{"workspace/a": "x", "inputs/prompt": "go"})

	rec := startExec(t, h, execToken, "k1", goodStart("task"), input)
	if rec.Code != 202 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	v := decodeView(t, rec)
	if rec.Header().Get("Location") != "/v1/executions/"+v.ID || v.State != "accepted" || v.Environment.Image != execImage || v.Environment.RuntimeImage != execRT ||
		v.Limits.MaxRequests != 50 || v.Input.Bytes != int64(len(input)) || v.Artifact.State != "unavailable" || v.Artifact.Reason != "not_collected" || v.Termination != nil {
		t.Fatalf("view: %+v", v)
	}
	if again := startExec(t, h, execToken, "k1", goodStart("task"), input); again.Code != 200 || decodeView(t, again).ID != v.ID {
		t.Fatalf("replay: %d", again.Code)
	}
	conflict := startExec(t, h, execToken, "k1", strings.Replace(goodStart("task"), `"maxRequests":50`, `"maxRequests":51`, 1), input)
	if conflict.Code != 409 || decodeError(t, conflict).Error.Code != "EXECUTION_IDEMPOTENCY_CONFLICT" {
		t.Fatalf("conflict: %d %s", conflict.Code, conflict.Body.String())
	}

	rejects := []struct {
		name    string
		key     string
		request string
		input   []byte
		status  int
		code    string
	}{
		{"protocol", "r1", strings.Replace(goodStart("task"), `"responses"`, `"completions"`, 1), input, 422, "EXECUTION_PROTOCOL_NOT_ALLOWED"},
		{"model", "r2", strings.Replace(goodStart("task"), `"gpt-x"`, `"bad model"`, 1), input, 422, "EXECUTION_MODEL_NOT_ALLOWED"},
		{"requests", "r3", strings.Replace(goodStart("task"), `"maxRequests":50`, `"maxRequests":999999`, 1), input, 422, "EXECUTION_REQUEST_LIMIT_EXCEEDED"},
		{"concurrency", "r4", strings.Replace(goodStart("task"), `"maxConcurrent":2`, `"maxConcurrent":99`, 1), input, 422, "EXECUTION_CONCURRENCY_LIMIT_EXCEEDED"},
		{"path", "r5", goodStart("task"), inputTgz(t, map[string]string{"workspace/../x": "x"}), 422, "EXECUTION_INPUT_PATH_INVALID"},
		{"archive", "r6", goodStart("task"), []byte("not gzip"), 422, "EXECUTION_INPUT_INVALID"},
		{"environment", "r7", goodStart("missing"), input, 422, "ENVIRONMENT_NOT_ADMITTED"},
		{"unknown field", "r8", `{"environment":"task","protocols":["responses"],"models":["m"],"maxRequests":1,"maxConcurrent":1,"image":"evil"}`, input, 400, "INVALID_ARGUMENT"},
		{"malformed request", "r9", `{`, input, 400, "INVALID_ARGUMENT"},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			rec := startExec(t, h, execToken, tc.key, tc.request, tc.input)
			if got := decodeError(t, rec); rec.Code != tc.status || got.Error.Code != tc.code {
				t.Fatalf("%d %+v", rec.Code, got.Error)
			}
		})
	}

	if rec := startExec(t, h, execToken, "", goodStart("task"), input); rec.Code != 400 {
		t.Fatalf("missing key: %d", rec.Code)
	}
	if rec := execDo(t, h, "POST", "/v1/executions", execToken, "ct", bytes.NewBufferString(`{}`), "application/json"); rec.Code != 400 {
		t.Fatalf("non-multipart: %d", rec.Code)
	}

	// 并发上限满后直接拒绝（k1 已占一个名额）。
	for i := 2; i <= service.MaxActiveExecutions; i++ {
		if rec := startExec(t, h, execToken, fmt.Sprintf("fill%d", i), goodStart("task"), input); rec.Code != 202 {
			t.Fatalf("fill %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	full := startExec(t, h, execToken, "overflow", goodStart("task"), input)
	if full.Code != 429 || decodeError(t, full).Error.Code != "EXECUTION_CONCURRENCY_FULL" {
		t.Fatalf("overflow: %d %s", full.Code, full.Body.String())
	}
}

func TestExecutionQueryCancelAndRetrieve(t *testing.T) {
	s, h := newExecutionServer(t)
	input := inputTgz(t, map[string]string{"workspace/a": "x"})
	id := decodeView(t, startExec(t, h, execToken, "k", goodStart("task"), input)).ID

	if rec := execDo(t, h, "GET", "/v1/executions/"+id, execToken, "", nil, ""); rec.Code != 200 || decodeView(t, rec).State != "accepted" {
		t.Fatalf("get: %d %s", rec.Code, rec.Body.String())
	}
	if rec := execDo(t, h, "GET", "/v1/executions/exe-missing", execToken, "", nil, ""); rec.Code != 404 {
		t.Fatalf("missing: %d", rec.Code)
	}
	if rec := execDo(t, h, "GET", "/v1/executions/"+id+"/artifact", execToken, "", nil, ""); rec.Code != 409 || decodeError(t, rec).Error.Code != "EXECUTION_ARTIFACT_NOT_READY" {
		t.Fatalf("not ready: %d %s", rec.Code, rec.Body.String())
	}

	cancelled := execDo(t, h, "POST", "/v1/executions/"+id+"/cancel", execToken, "", nil, "")
	cv := decodeView(t, cancelled)
	if cancelled.Code != 200 || cv.State != "accepted" || cv.Termination != nil || cv.CancelRequestedAt == "" || cv.Artifact.Reason != execution.ArtifactNotCollected {
		t.Fatalf("cancel: %d %s", cancelled.Code, cancelled.Body.String())
	}
	repeat := decodeView(t, execDo(t, h, "POST", "/v1/executions/"+id+"/cancel", execToken, "", nil, ""))
	if repeat.Termination != nil || repeat.CancelRequestedAt != cv.CancelRequestedAt {
		t.Fatalf("repeat cancel rewrote the fact: %+v", repeat.Termination)
	}
	if rec := execDo(t, h, "GET", "/v1/executions/"+id+"/artifact", execToken, "", nil, ""); rec.Code != 409 || decodeError(t, rec).Error.Code != "EXECUTION_ARTIFACT_NOT_READY" {
		t.Fatalf("cancelled artifact: %d %s", rec.Code, rec.Body.String())
	}

	// 任务成功且产物可取回；随后超过产物期限：410，不触发重跑。
	ok := decodeView(t, startExec(t, h, execToken, "k2", goodStart("task"), input)).ID
	exit := 0
	// 终止于 48 小时前：超过产物期限（24h）、未超过记录期限（7d）。
	at := execution.FormatTime(time.Now().Add(-48 * time.Hour))
	if _, _, err := fixtureStore(s).TerminateExecution(t.Context(), ok, execution.Termination{At: at, Source: "kubelet", Reason: "exited", ExitCode: &exit}, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.executions.PutArtifact(t.Context(), ok, strings.NewReader("tarball")); err != nil {
		t.Fatal(err)
	}
	rec := execDo(t, h, "GET", "/v1/executions/"+ok+"/artifact", execToken, "", nil, "")
	if rec.Code != 200 || rec.Body.String() != "tarball" || rec.Header().Get("X-Artifact-SHA256") == "" || rec.Header().Get("Content-Type") != "application/gzip" {
		t.Fatalf("retrieve: %d %q %v", rec.Code, rec.Body.String(), rec.Header())
	}
	if err := s.executions.Cleanup(t.Context()); err != nil {
		t.Fatal(err)
	}
	rec = execDo(t, h, "GET", "/v1/executions/"+ok+"/artifact", execToken, "", nil, "")
	if rec.Code != 410 || decodeError(t, rec).Error.Code != "EXECUTION_ARTIFACT_EXPIRED" {
		t.Fatalf("expired: %d %s", rec.Code, rec.Body.String())
	}
}

func multipartParts(t *testing.T, parts [][2]string) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, p := range parts {
		w, err := mw.CreateFormFile(p[0], p[0])
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(p[1]))
	}
	_ = mw.Close()
	return &body, mw.FormDataContentType()
}

func TestStartExecutionRejectsMalformedBodies(t *testing.T) {
	s, h := newExecutionServer(t)
	input := string(inputTgz(t, map[string]string{"workspace/a": "x"}))
	good := goodStart("task")
	cases := []struct {
		name   string
		parts  [][2]string
		status int
		code   string
	}{
		{"extra closing brace", [][2]string{{"request", good + "}"}, {"input", input}}, 400, "INVALID_ARGUMENT"},
		{"second json value", [][2]string{{"request", good + good}, {"input", input}}, 400, "INVALID_ARGUMENT"},
		{"valid json then whitespace beyond limit then garbage", [][2]string{{"request", good + strings.Repeat(" ", maxExecutionRequestPartBytes) + "x"}, {"input", input}}, 413, "EXECUTION_INPUT_TOO_LARGE"},
		{"extra part", [][2]string{{"request", good}, {"input", input}, {"extra", "x"}}, 400, "INVALID_ARGUMENT"},
		{"parts out of order", [][2]string{{"input", input}, {"request", good}}, 400, "INVALID_ARGUMENT"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, ctype := multipartParts(t, tc.parts)
			rec := execDo(t, h, "POST", "/v1/executions", execToken, fmt.Sprintf("bad-%d", i), body, ctype)
			if got := decodeError(t, rec); rec.Code != tc.status || got.Error.Code != tc.code {
				t.Fatalf("%d %+v", rec.Code, got.Error)
			}
		})
	}
	if active, used, err := fixtureStore(s).ExecutionAccounting(t.Context()); err != nil || active != 0 || used != 0 {
		t.Fatalf("malformed bodies created state: %d %d %v", active, used, err)
	}
}
