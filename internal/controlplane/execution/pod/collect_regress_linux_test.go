//go:build linux

package pod

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/execution/protocol"
)

// collect 失败后不得继续暴露上一次成功的 bundle（整体拒绝、不留产物）。
func TestBundleNotServedAfterFailedCollect(t *testing.T) {
	e := newCollectorEnv(t, func(c *CollectorConfig) { c.Limits.MaxFileBytes = 16 })
	e.write(t, "session/a.txt", "ok")
	if _, err := e.collect(t); err != nil {
		t.Fatalf("first collect: %v", err)
	}
	if _, err := e.cl.Do(t.Context(), protocol.PathBundle, nil); err != nil {
		t.Fatalf("bundle after good collect: %v", err)
	}

	e.write(t, "session/big.txt", "this file is longer than sixteen bytes")
	_, err := e.collect(t)
	wantStatus(t, err, 422, protocol.CodeFileTooLarge)

	_, err = e.cl.Do(t.Context(), protocol.PathBundle, nil)
	wantStatus(t, err, 409, protocol.CodeBundleNotReady)
}

// 被排除的条目不得计入 MaxEntries 预算：排除项不产生 bundle 内容，超限判定只看保留项。
func TestExcludedEntriesDoNotCountAgainstBudget(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "session"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"skip.txt", "a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(root, "session", name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// 保留条目：session/ + a.txt + b.txt = 3，等于上限，应通过。
	lim := CollectLimits{MaxEntries: 3, MaxFileBytes: 1 << 20, MaxTotal: 1 << 20}
	if _, err := collectBundle(r, []string{"session"}, []string{"session/skip.txt"}, lim, collectHooks{}); err != nil {
		t.Fatalf("excluded entry counted against budget: %v", err)
	}
	// 对照：不排除时 4 个条目超过上限 3，必须拒绝。
	if _, err := collectBundle(r, []string{"session"}, nil, lim, collectHooks{}); err == nil {
		t.Fatal("4 entries accepted under MaxEntries=3")
	}
}
