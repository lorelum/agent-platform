package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
)

func TestRetireTasksMigration(t *testing.T) {
	for _, populated := range []bool{false, true} {
		name := "empty"
		if populated {
			name = "populated"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "existing.db")
			db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			goose.SetBaseFS(migrationsFS)
			if err := goose.SetDialect("sqlite"); err != nil {
				t.Fatal(err)
			}
			if err := goose.UpTo(db, "migrations", 7); err != nil {
				t.Fatal(err)
			}
			exec := func(query string) {
				t.Helper()
				if _, err := db.Exec(query); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO catalog_profiles (id, framework, name, data_json) VALUES ('p1', 'codex', 'profile', '{}')`)
			exec(`INSERT INTO containers (id, name, framework, status) VALUES ('c1', 'worker', 'codex', 'running')`)
			exec(`INSERT INTO sessions (id, container_id, status) VALUES ('s1', 'c1', 'running')`)
			exec(`INSERT INTO audit_logs (id, who, action, target, detail_json) VALUES ('a1', 'system', 'create', 'c1', '{}')`)
			// 独立队列表即使有历史数据，也不属于本次迁移的删除范围。
			exec(`CREATE TABLE taskqueue (id TEXT PRIMARY KEY, payload BLOB)`)
			exec(`INSERT INTO taskqueue VALUES ('q1', X'0102')`)
			if populated {
				exec(`INSERT INTO tasks (id, status, payload_json) VALUES ('t1', 'pending', '{"input":"preserve"}')`)
			}
			s, err := Open(context.Background(), path)
			if populated {
				if err == nil {
					s.Close()
					t.Fatal("nonempty tasks must block migration")
				}
				if !strings.Contains(err.Error(), "tasks_nonempty_requires_explicit_disposition") {
					t.Fatalf("unclear error: %v", err)
				}
				var payload string
				if err := db.QueryRow(`SELECT payload_json FROM tasks WHERE id='t1'`).Scan(&payload); err != nil || payload != `{"input":"preserve"}` {
					t.Fatalf("tasks data lost: %q, %v", payload, err)
				}
				var version int
				if err := db.QueryRow(`SELECT max(version_id) FROM goose_db_version WHERE is_applied=1`).Scan(&version); err != nil || version != 7 {
					t.Fatalf("failed migration advanced version: %d, %v", version, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				var count int
				if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='tasks'`).Scan(&count); err != nil || count != 0 {
					t.Fatalf("tasks remains: %d, %v", count, err)
				}
			}
			for _, tt := range []struct{ query, want string }{
				{`SELECT name FROM containers WHERE id='c1'`, "worker"},
				{`SELECT container_id FROM sessions WHERE id='s1'`, "c1"},
				{`SELECT data_json FROM catalog_profiles WHERE id='p1'`, "{}"},
				{`SELECT detail_json FROM audit_logs WHERE id='a1'`, "{}"},
				{`SELECT hex(payload) FROM taskqueue WHERE id='q1'`, "0102"},
			} {
				var value string
				if err := db.QueryRow(tt.query).Scan(&value); err != nil {
					t.Fatal(err)
				}
				if value != tt.want {
					t.Fatalf("non-target data changed: %q, want %q", value, tt.want)
				}
			}
			if populated {
				// 模拟操作者已备份、确认用途并显式清除后重试，而非自动丢弃数据。
				exec(`DELETE FROM tasks`)
				s, err := Open(context.Background(), path)
				if err != nil {
					t.Fatalf("retry after explicit disposition: %v", err)
				}
				defer s.Close()
			}
			if err := goose.DownTo(db, "migrations", 7); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := db.QueryRow(`SELECT count(*) FROM tasks`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("down must restore empty schema: count=%d err=%v", count, err)
			}
			if err := goose.Up(db, "migrations"); err != nil {
				t.Fatalf("up after down: %v", err)
			}
			if err := goose.Up(db, "migrations"); err != nil {
				t.Fatalf("repeated up: %v", err)
			}
			if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('tasks', 'retire_tasks_guard')`).Scan(&count); err != nil || count != 0 {
				t.Fatalf("retired tables remain: %d, %v", count, err)
			}

		})
	}
}
