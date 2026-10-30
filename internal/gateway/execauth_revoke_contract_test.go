package gateway

import "testing"

// 契约（contracts/http/gateway.yaml DELETE 描述、ADR 0021 §3）：撤销只作用于本进程已登记的条目。
// 未知 id 的 DELETE 返回 200 且不产生状态，之后同 id 的 PUT 正常登记；撤销不得影响其他条目。
func TestExecUnknownRevokeLeavesNoStateAndOthersUnaffected(t *testing.T) {
	env := newExecEnv(t, execEnvOpts{})
	env.register(t, "live", authSpec{token: "tok-live"})

	if code, m, _ := env.adminReq(t, "DELETE", "ghost", "", true); code != 200 || m["revoked"] != true {
		t.Fatalf("未知 id DELETE 应返回 200: %d %v", code, m)
	}
	if code, ec, _ := env.call(t, "/v1/responses", "tok-live", reqBody); code != 200 {
		t.Fatalf("未知 id 的撤销不得影响已登记条目: %d %q", code, ec)
	}

	// 未知 id 的撤销不产生墓碑：之后同 id 的 PUT 必须能登记。
	if code, _, _ := env.adminReq(t, "PUT", "ghost", authSpec{token: "tok-ghost"}.body(env), true); code != 200 {
		t.Fatalf("未知 id 撤销后 PUT 同 id 应登记成功（契约语义）: %d", code)
	}
	if code, ec, _ := env.call(t, "/v1/responses", "tok-ghost", reqBody); code != 200 {
		t.Fatalf("重新登记后的令牌应可用: %d %q", code, ec)
	}
}
