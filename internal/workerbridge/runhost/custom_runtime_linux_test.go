//go:build linux

package runhost

import (
	"os"
	"path/filepath"
	"testing"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

func TestCustomLookupRequiresAnExplicitHTTPSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "source.json")
	for _, config := range []string{"", `{"command":"native-server"}`, `{"url":"file:///tmp/server"}`, `{"url":"https://example.invalid/","stdio":true}`} {
		if config != "" {
			if err := os.WriteFile(path, []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if _, digest, failure := customMCPSource(path); digest != "" || failure != wire.MCPSourceUnavailable {
			t.Fatalf("missing/invalid source was accepted: %s", failure)
		}
	}
}
