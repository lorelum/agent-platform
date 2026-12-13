// Package sqlitetest provides isolated current-schema databases for integration tests.
package sqlitetest

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
)

var emptySchema = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "ap-sqlitetest-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "empty.db")
	store, err := sqlite.Open(context.Background(), path)
	if err != nil {
		return nil, err
	}
	// The last connection must close and checkpoint the WAL before copying the main file.
	if err := store.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

// New returns a private writable store and its path. Migration tests must build their own historical database.
func New(t *testing.T) (*sqlite.Store, string) {
	t.Helper()
	schema, err := emptySchema()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "store.db")
	if err := os.WriteFile(path, schema, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}
