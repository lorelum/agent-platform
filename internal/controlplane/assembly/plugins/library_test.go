package plugins

import (
	"github.com/lorelum/agent-platform/internal/controlplane/assembly/skills"
	"testing"
)

func TestNativeCatalogMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, agent, file, raw string
		count                  int
		invalid                bool
	}{
		{"codex available defaults", "codex", ".agents/plugins/marketplace.json", `{"name":"native","plugins":[{"name":"probe","source":{"source":"local","path":"./plugins/probe"},"policy":{}},{"name":"hidden","source":"./hidden","policy":{"installation":"NOT_AVAILABLE"}}]}`, 1, false},
		{"omp malformed entries excluded", "omp", ".claude-plugin/marketplace.json", `{"name":"native","owner":{"name":"owner"},"plugins":[{"name":"probe","source":"./probe"},{"name":"PROBE","source":"./duplicate"},{"name":"bad/name","source":"./bad"},{"name":"bad","source":{"source":"unknown"}}]}`, 1, false},
		{"omp owner required", "omp", ".omp-plugin/marketplace.json", `{"name":"native","plugins":[]}`, 0, true},
		{"malformed catalog", "codex", ".agents/plugins/marketplace.json", `{"name":"native","plugins":{}}`, 0, true},
		{"credential source entry excluded", "omp", ".omp-plugin/marketplace.json", `{"name":"native","owner":{"name":"owner"},"plugins":[{"name":"probe","source":{"source":"url","url":"https://user:secret@example.com/repo"}}]}`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, entries, err := parseCatalog(tc.agent, []skills.File{{Path: tc.file, Data: []byte(tc.raw)}})
			if (err != nil) != tc.invalid || (!tc.invalid && (name != "native" || len(entries) != tc.count)) {
				t.Fatalf("unexpected native parsing: %s %+v %v", name, entries, err)
			}
		})
	}
	_, _, err := parseCatalog("omp", []skills.File{{Path: ".omp-plugin/marketplace.json", Data: []byte(`{`)}, {Path: ".claude-plugin/marketplace.json", Data: []byte(`{"name":"fallback","owner":{"name":"owner"},"plugins":[]}`)}})
	if err == nil {
		t.Fatal("malformed preferred native catalog silently fell back")
	}
}
