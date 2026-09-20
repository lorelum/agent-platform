package lifecycle

import (
	"encoding/json"
	"testing"
)

// TestDecodeReloadResult（#174）：TS 应答 {restarted} 解析——false 是幂等
// 重入（期望内容已生效，非失败），坏 JSON 显式报错。
func TestDecodeReloadResult(t *testing.T) {
	restarted, err := decodeReloadResult(json.RawMessage(`{"restarted":true}`))
	if err != nil || !restarted {
		t.Fatalf("restarted=true 解析错: %v %v", restarted, err)
	}
	restarted, err = decodeReloadResult(json.RawMessage(`{"restarted":false}`))
	if err != nil || restarted {
		t.Fatalf("restarted=false（幂等重入）解析错: %v %v", restarted, err)
	}
	if _, err = decodeReloadResult(json.RawMessage(`{bad`)); err == nil {
		t.Fatal("坏 JSON 期望报错")
	}
}
