package mcpprojection

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestSnapshotJSONSerializationAndDigestDeterministic(t *testing.T) {
	if MaxBytes != 256<<10 {
		t.Fatalf("MaxBytes = %d, want %d", MaxBytes, 256<<10)
	}

	const (
		stdioSecretDigest = "secret-digest-must-not-serialize"
		stdioCopyOf       = "public-copy-must-not-serialize"
		httpSecretDigest  = "another-secret-digest"
		httpCopyOf        = "public-version-1"
	)

	snapshot := Snapshot{
		Agents: map[string][]Source{
			"codex": {
				{
					ID:           "mcp-0123456789abcdef01234567",
					Name:         "Stdio Fixture",
					Revision:     2,
					SecretDigest: stdioSecretDigest,
					CopyOf:       stdioCopyOf,
					Enabled:      true,
					Transport:    "stdio",
					Command:      "npx",
					Args:         []string{"-y", "@example/mcp"},
					Env:          map[string]string{"ALPHA": "1", "TOKEN": "secret-env"},
					CWD:          "/workspace",
				},
			},
			"omp": {
				{
					ID:           "mcp-fedcba9876543210fedcba98",
					Name:         "HTTP Fixture",
					Revision:     3,
					SecretDigest: httpSecretDigest,
					CopyOf:       httpCopyOf,
					Enabled:      true,
					Transport:    "http",
					URL:          "https://example.invalid/mcp",
					Headers:      map[string]string{"Authorization": "Bearer fixture", "X-Custom": "value"},
				},
			},
		},
		Owned: map[string][]string{
			"codex": {"mcp-0123456789abcdef01234567"},
			"omp":   {"mcp-fedcba9876543210fedcba98"},
		},
	}

	gotBytes, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}

	const wantJSON = `{"agents":{"codex":[{"id":"mcp-0123456789abcdef01234567","name":"Stdio Fixture","revision":2,"enabled":true,"transport":"stdio","command":"npx","args":["-y","@example/mcp"],"env":{"ALPHA":"1","TOKEN":"secret-env"},"cwd":"/workspace"}],"omp":[{"id":"mcp-fedcba9876543210fedcba98","name":"HTTP Fixture","revision":3,"enabled":true,"transport":"http","url":"https://example.invalid/mcp","headers":{"Authorization":"Bearer fixture","X-Custom":"value"}}]},"owned":{"codex":["mcp-0123456789abcdef01234567"],"omp":["mcp-fedcba9876543210fedcba98"]}}`
	if string(gotBytes) != wantJSON {
		t.Fatalf("JSON bytes mismatch:\n got: %s\nwant: %s", gotBytes, wantJSON)
	}

	for _, forbidden := range []string{stdioSecretDigest, stdioCopyOf, httpSecretDigest, httpCopyOf, "SecretDigest", "CopyOf", "secretDigest", "copyOf"} {
		if strings.Contains(string(gotBytes), forbidden) {
			t.Fatalf("serialized snapshot leaked ignored metadata %q: %s", forbidden, gotBytes)
		}
	}

	sum := sha256.Sum256(gotBytes)
	gotDigest := hex.EncodeToString(sum[:])
	const wantDigest = "d048a269285364a7e97edfa8ceba13d811373e4ba78c9b220ae607ba3ec437ee"
	if gotDigest != wantDigest {
		t.Fatalf("SHA-256 digest = %s, want %s", gotDigest, wantDigest)
	}

	var decoded Snapshot
	if err := json.Unmarshal(gotBytes, &decoded); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	wantDecoded := snapshot
	wantDecoded.Agents = map[string][]Source{
		"codex": {snapshot.Agents["codex"][0]},
		"omp":   {snapshot.Agents["omp"][0]},
	}
	wantDecoded.Agents["codex"][0].SecretDigest, wantDecoded.Agents["codex"][0].CopyOf = "", ""
	wantDecoded.Agents["omp"][0].SecretDigest, wantDecoded.Agents["omp"][0].CopyOf = "", ""
	if !reflect.DeepEqual(decoded, wantDecoded) {
		t.Fatalf("round-trip snapshot mismatch:\n got: %+v\nwant: %+v", decoded, wantDecoded)
	}
}
