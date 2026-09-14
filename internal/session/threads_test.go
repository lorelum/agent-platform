package session

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lorelum/agent-platform/internal/runtime"
)

type fakeThreadRuntime struct {
	method string
	params any
	result json.RawMessage
}

func (f *fakeThreadRuntime) Call(_ context.Context, method string, params any) (json.RawMessage, error) {
	f.method, f.params = method, params
	return f.result, nil
}
func (f *fakeThreadRuntime) On(string, runtime.EventHandler) {}

// TestListThreadsParamsPassthrough 分页参数白名单透传（零值不带）。
func TestListThreadsParamsPassthrough(t *testing.T) {
	rt := &fakeThreadRuntime{result: json.RawMessage(`{"threads":[]}`)}
	m := NewManager(rt, nil, nil)
	if _, err := m.ListThreads(context.Background(), "c1", 0, ""); err != nil {
		t.Fatal(err)
	}
	if rt.method != "session/list" || len(rt.params.(map[string]any)) != 0 {
		t.Fatalf("零值应不带参数: method=%s params=%v", rt.method, rt.params)
	}
	if _, err := m.ListThreads(context.Background(), "c1", 25, "cur-1"); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"limit": float64(25), "cursor": "cur-1"}
	raw, _ := json.Marshal(rt.params)
	var got map[string]any
	_ = json.Unmarshal(raw, &got)
	if len(got) != 2 || got["limit"] != want["limit"] || got["cursor"] != want["cursor"] {
		t.Fatalf("分页透传错: %v", got)
	}
}

// TestListThreadsResultDecode TS 投影形态解析（指针字段承载 null）。
func TestListThreadsResultDecode(t *testing.T) {
	rt := &fakeThreadRuntime{result: json.RawMessage(`{
		"threads":[{"threadId":"t-1","name":null,"preview":"手机消息","model":"m","reasoningEffort":"medium","createdAt":1,"updatedAt":2,"status":{"type":"notLoaded"}}],
		"nextCursor":"c-2","backwardsCursor":null}`)}
	m := NewManager(rt, nil, nil)
	result, err := m.ListThreads(context.Background(), "c1", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Threads) != 1 || result.Threads[0].ThreadID != "t-1" || result.Threads[0].Preview == nil || *result.Threads[0].Preview != "手机消息" {
		t.Fatalf("解析错: %+v", result)
	}
	if result.Threads[0].Name != nil || result.BackwardsCursor != nil || result.NextCursor == nil || *result.NextCursor != "c-2" {
		t.Fatalf("null 语义错: %+v", result)
	}
}

// TestListThreadsBadResult 显式失败（不静默半完成）。
func TestListThreadsBadResult(t *testing.T) {
	rt := &fakeThreadRuntime{result: json.RawMessage(`not-json`)}
	m := NewManager(rt, nil, nil)
	if _, err := m.ListThreads(context.Background(), "c1", 0, ""); err == nil {
		t.Fatal("坏响应应报错")
	}
}
