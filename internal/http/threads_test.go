package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/runtime"
)

// threadsRuntime fake：记录调用并返回预设 thread/list 投影
// （实现 containerCaller 四参形态——tcp 路由的真实接口）。
type threadsRuntime struct {
	method string
	params any
	result json.RawMessage
}

func (f *threadsRuntime) Call(_ context.Context, _, method string, params any) (json.RawMessage, error) {
	f.method, f.params = method, params
	return f.result, nil
}
func (f *threadsRuntime) On(string, runtime.EventHandler) {}

// TestThreadsRoute 列表端点：200 投影响应 / limit 校验 400 / 未装配 503。
func TestThreadsRoute(t *testing.T) {
	s := newSessionTestServer(t, "test-token")
	if s.sessMgr == nil {
		t.Fatal("测试服务器缺 session manager")
	}
	fake := &threadsRuntime{result: json.RawMessage(`{"threads":[{"threadId":"t-1","preview":"手机上发的消息","model":"z-ai/glm-5.3-flash","reasoningEffort":"medium","createdAt":1,"updatedAt":2,"status":{"type":"notLoaded"}}],"nextCursor":null,"backwardsCursor":null}`)}
	s.sessMgr.SetRouter(fake)

	rec := doReq(t, s.Handler(), "GET", "/v1/containers/c-1/threads?limit=10", "test-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("threads=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	threads, _ := body["threads"].([]any)
	if len(threads) != 1 || !strings.Contains(rec.Body.String(), "手机上发的消息") {
		t.Fatalf("响应投影错: %s", rec.Body.String())
	}
	// 泄漏反向：不透出 rollout path 等本地细节
	if strings.Contains(rec.Body.String(), "path") {
		t.Fatalf("响应不得包含 path: %s", rec.Body.String())
	}

	// limit 非法 → 400
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-1/threads?limit=0", "test-token")
	if rec.Code != http.StatusBadRequest || decodeError(t, rec).Error.Code != "INVALID_ARGUMENT" {
		t.Fatalf("limit=0 期望 400，got %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-1/threads?limit=101", "test-token")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("limit=101 期望 400，got %d", rec.Code)
	}
	// 未认证 → 401
	rec = doReq(t, s.Handler(), "GET", "/v1/containers/c-1/threads", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未认证期望 401，got %d", rec.Code)
	}

	// session manager 未装配（裸 API 形态）→ 503
	bare := newTestServer(t, "test-token")
	rec = doReq(t, bare.Handler(), "GET", "/v1/containers/c-1/threads", "test-token")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("未装配期望 503，got %d body=%s", rec.Code, rec.Body.String())
	}
}
