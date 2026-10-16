package workerops

import (
	"context"
	"net"
	"testing"
	"time"
)

// Attach 只登记连接意图（#289）：立即返回、幂等，后台循环开始管理通道（拉取 token），
// 健康等待留给 Register 的 provision/恢复链。
func TestManagerAttachStartsChannelWithoutWaitingForHealth(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	tok := &tokenFake{token: "tok-1"}
	m := fastManager(t, tok)
	ctx := context.Background()
	t.Cleanup(func() { _ = m.Unregister(ctx, "ctr-attach") })

	start := time.Now()
	if created := m.Attach("ctr-attach", addr); !created {
		t.Fatal("first Attach must create the handle")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Attach waited for channel health: %v", elapsed)
	}
	if created := m.Attach("ctr-attach", addr); created {
		t.Fatal("second Attach must not create a second handle")
	}
	if _, ok := m.Snapshot("ctr-attach"); !ok {
		t.Fatal("attached container has no channel snapshot")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if gets, _ := tok.counts(); gets >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("attached handle never started connection management")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
