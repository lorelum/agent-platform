// Package mcpprojection defines the accepted MCP projection schema shared
// between control-plane assembly and the resident worker bridge.
package mcpprojection

const MaxBytes = 256 << 10

type Source struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Revision     int64             `json:"revision"`
	SecretDigest string            `json:"-"`
	CopyOf       string            `json:"-"`
	Enabled      bool              `json:"enabled"`
	Transport    string            `json:"transport"`
	Command      string            `json:"command,omitempty"`
	Args         []string          `json:"args,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	CWD          string            `json:"cwd,omitempty"`
	URL          string            `json:"url,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
}

type Snapshot struct {
	Agents map[string][]Source `json:"agents"`
	Owned  map[string][]string `json:"owned"`
}
