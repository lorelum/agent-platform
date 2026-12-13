//go:build linux

package pod

import (
	"context"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/execution/protocol"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectRejectsManifestAboveProtocolBudget(t *testing.T) {
	e := newCollectorEnv(t)
	dir := filepath.Join(e.root, "workspace", "candidate")
	for range 5 {
		dir = filepath.Join(dir, strings.Repeat("d", 200))
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%04d%s", i, strings.Repeat("f", 196))), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	_, err := e.cl.Collect(context.Background())
	wantStatus(t, err, 422, "manifest_too_large")
	_, err = e.cl.Do(context.Background(), protocol.PathBundle, nil)
	wantStatus(t, err, 409, protocol.CodeBundleNotReady)
}
