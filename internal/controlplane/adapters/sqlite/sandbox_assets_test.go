package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func TestSandboxAssetsMigrationFromV60ConcurrencyAndReadFailure(t *testing.T) {
	ctx := context.Background()
	srcPath := filepath.Join(t.TempDir(), "legacy-v60.db")
	rawDB, err := sql.Open("sqlite", srcPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	migrations, err := migrationProvider(rawDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 60); err != nil {
		t.Fatal(err)
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := rawDB.Exec(q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	keyDigest := sha256.Sum256([]byte("legacy-caller-token-0123456789abcdef"))
	req := sandbox.CreateRequest{Template: "legacy-tmpl"}
	defaults := sandbox.RequestDefaults{
		ResourceProfile:            sandbox.ResourceProfileStandard,
		Network:                    sandbox.NetworkNone,
		QueueTimeoutSeconds:        sandbox.DefaultQueueTimeoutSeconds,
		ProvisioningTimeoutSeconds: sandbox.DefaultProvisioningTimeoutSeconds,
		IdleTimeoutSeconds:         sandbox.DefaultIdleTimeoutSeconds,
		TTLSeconds:                 sandbox.DefaultTTLSeconds,
	}
	fp, err := sandbox.ComputeCreateFingerprint(req, defaults)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(`INSERT INTO accounts (id, username, password_hash, admin, enabled, credential_revision) VALUES ('usr-60', 'owner60', '$2a$10$hashplaceholder', 0, 1, 1)`)
	mustExec(`INSERT INTO containers (id, name, framework, status, owner_user_id) VALUES ('ctr-60', 'worker60', 'codex', 'running', 'usr-60')`)
	mustExec(`INSERT INTO sandbox_caller_bootstrap VALUES (1)`)
	mustExec(`INSERT INTO sandbox_callers (caller_id, revision, enabled, max_active, max_queued, allow_internet, gateway_json) VALUES ('caller-60', 1, 1, 2, 4, 0, 'null')`)
	mustExec(`INSERT INTO sandbox_caller_keys (key_id, caller_id, digest) VALUES ('key-60', 'caller-60', ?)`, keyDigest[:])
	mustExec(`INSERT INTO sandboxes (
		id, caller_id, create_key, request_fingerprint, creation_id,
		request_defaults_json, template_name, network, resource_profile,
		template_snapshot_json, template_env_json, labels_json,
		queue_timeout_seconds, provisioning_timeout_seconds, idle_timeout_seconds, ttl_seconds,
		state, write_fenced, created_at, queue_deadline_at,
		secret_name, secret_op, secret_cleaned,
		pod_name, pod_op, pod_cleaned,
		gateway_auth_op, gateway_auth_cleaned, updated_at
	) VALUES (
		'22222222-2222-4222-8222-222222222222', 'caller-60', 'ck-v60', ?, 'cid-v60',
		'{"resourceProfile":"standard","network":"none","queueTimeoutSeconds":300,"provisioningTimeoutSeconds":120,"idleTimeoutSeconds":300,"ttlSeconds":1800}',
		'legacy-tmpl', 'none', 'standard',
		'{"name":"legacy-tmpl","platform":"linux/amd64","imageDigest":"registry.example.internal/sandbox/legacy@sha256:1111111111111111111111111111111111111111111111111111111111111111","daemonImageDigest":"registry.example.internal/ap/daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222","uid":1000,"gid":1000,"defaultWorkdir":"/work/workspace","cpuMillis":2000,"memoryMiB":4096,"ephemeralStorageMiB":4096,"workVolumeMiB":4096}',
		'{"LEGACY":"1"}', '{"env":"v60"}',
		300, 120, 300, 1800,
		'ready', 0, '2026-12-24T12:00:00Z', '2026-12-24T12:05:00Z',
		'sbx-22222222-2222-4222-8222-222222222222-tls', 'succeeded', 0,
		'sbx-22222222-2222-4222-8222-222222222222', 'succeeded', 0,
		'never_started', 1, '2026-12-24T12:01:00Z'
	)`, fp)
	mustExec(`INSERT INTO sandbox_execs (
		sandbox_id, caller_id, exec_id, op_key, request_fingerprint, cwd, timeout_seconds, status, dispatch_confirmed,
		exit_code, stdout_bytes, stdout_retained_bytes, stderr_bytes, stderr_retained_bytes,
		created_at, updated_at
	) VALUES (
		'22222222-2222-4222-8222-222222222222', 'caller-60', 'exec-v60', 'op-v60', 'sha256:abcd', '/work/workspace', 300, 'succeeded', 1,
		0, 5, 5, 0, 0, '2026-12-24T12:01:00Z', '2026-12-24T12:01:05Z'
	)`)
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	copyPath := filepath.Join(t.TempDir(), "upgraded-v61.db")
	rawBytes, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := Open(ctx, copyPath)
	if err != nil {
		t.Fatalf("production Open() upgrade failed: %v", err)
	}
	defer store.Close()

	// Legacy ownership, caller key, sandbox snapshot, exec history and createKey replay must remain intact.
	ownerCtx := accounts.WithAccess(ctx, accounts.Access{ActorID: "usr-60", OwnerID: "usr-60"})
	if ctr, err := store.GetContainer(ownerCtx, "ctr-60"); err != nil || ctr.OwnerUserID != "usr-60" {
		t.Fatalf("legacy container lost: %+v err=%v", ctr, err)
	}
	if id, err := store.AuthenticateSandboxCaller(ctx, keyDigest); err != nil || id != "caller-60" {
		t.Fatalf("legacy caller key lost: id=%q err=%v", id, err)
	}
	sb, err := store.GetSandbox(ctx, "caller-60", "22222222-2222-4222-8222-222222222222")
	if err != nil || sb.TemplateSnapshot.ImageDigest != "registry.example.internal/sandbox/legacy@sha256:1111111111111111111111111111111111111111111111111111111111111111" || sb.TemplateEnv["LEGACY"] != "1" {
		t.Fatalf("legacy sandbox snapshot altered: %+v err=%v", sb, err)
	}
	if execs, _, err := store.ListSandboxExecs(ctx, "caller-60", sb.ID, 10, ""); err != nil || len(execs) != 1 || execs[0].ExecID != "exec-v60" {
		t.Fatalf("legacy exec history lost: %+v err=%v", execs, err)
	}
	replayed, created, err := store.AcceptSandbox(ctx, sandbox.AcceptParams{
		CallerID:  "caller-60",
		CreateKey: "ck-v60",
		Request:   req,
		PrepareNew: func(sandbox.CallerPolicy, *sandbox.TemplateSpec, bool, int, int) (sandbox.Sandbox, error) {
			t.Fatal("existing createKey must not enter PrepareNew")
			return sandbox.Sandbox{}, nil
		},
	})
	if err != nil || created || replayed.ID != sb.ID {
		t.Fatalf("old createKey replay broken after v61 upgrade: created=%v id=%s err=%v", created, replayed.ID, err)
	}

	// Empty assets state immediately after upgrade: unregistered daemon returns ErrDaemonNotReady on both list and detail.
	if d, err := store.GetSandboxDaemon(ctx); err != nil || d.ImageDigest != nil || d.Revision != 0 {
		t.Fatalf("unexpected initial daemon state: %+v err=%v", d, err)
	}
	if _, err := store.ListActiveSandboxTemplates(ctx); !errors.Is(err, sandbox.ErrDaemonNotReady) {
		t.Fatalf("expected ErrDaemonNotReady on list before daemon registration, got %v", err)
	}
	if _, err := store.GetActiveSandboxTemplate(ctx, "legacy-tmpl"); !errors.Is(err, sandbox.ErrDaemonNotReady) {
		t.Fatalf("expected ErrDaemonNotReady before daemon registration, got %v", err)
	}

	// Concurrent daemon initial registration and CAS updates allow exactly one winner.
	d1 := "registry.example.internal/ap/daemon@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	d2 := "registry.example.internal/ap/daemon@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	race := func(fn func() error) (error, error) {
		ch := make(chan error, 2)
		for range 2 {
			go func() { ch <- fn() }()
		}
		a, b := <-ch, <-ch
		if a != nil && b == nil {
			a, b = b, a
		}
		return a, b
	}
	if a, b := race(func() error { _, err := store.PutSandboxDaemon(ctx, d1, 0); return err }); a != nil || !errors.Is(b, sandbox.ErrAssetConflict) {
		t.Fatalf("concurrent initial daemon PUT: %v, %v", a, b)
	}
	// Once daemon IS registered with zero enabled templates, list returns empty slice (not error).
	if list, err := store.ListActiveSandboxTemplates(ctx); err != nil || len(list) != 0 {
		t.Fatalf("expected empty active templates when daemon registered and 0 templates, got %+v err=%v", list, err)
	}
	if a, b := race(func() error { _, err := store.PutSandboxDaemon(ctx, d2, 1); return err }); a != nil || !errors.Is(b, sandbox.ErrAssetConflict) {
		t.Fatalf("concurrent CAS daemon PUT: %v, %v", a, b)
	}

	// Concurrent template PATCH on same revision allows exactly one winner.
	tmplImg := "registry.example.internal/sandbox/app@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	if _, err := store.CreateSandboxTemplate(ctx, sandbox.ManagedTemplate{
		Name: "app", Platform: sandbox.PlatformLinuxAMD64, ImageDigest: tmplImg,
		UID: 1000, GID: 1000, DefaultWorkdir: sandbox.DefaultWorkdir,
		DefaultNetwork: sandbox.NetworkNone, ResourceProfile: sandbox.ResourceProfileStandard,
		DefaultEnv: map[string]string{"A": "1"}, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	uid2 := int64(2000)
	if a, b := race(func() error {
		_, err := store.UpdateSandboxTemplate(ctx, "app", sandbox.TemplatePatch{Revision: 1, UID: &uid2})
		return err
	}); a != nil || !errors.Is(b, sandbox.ErrAssetConflict) {
		t.Fatalf("concurrent template PATCH: %v, %v", a, b)
	}

	// Database read failures must fail closed and never masquerade as empty list or allow admission.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ListActiveSandboxTemplates(ctx); !errors.Is(err, sandbox.ErrUnavailable) {
		t.Fatalf("closed DB ListActiveSandboxTemplates got %v, want ErrUnavailable", err)
	}
	if _, err := store.GetActiveSandboxTemplate(ctx, "app"); !errors.Is(err, sandbox.ErrUnavailable) {
		t.Fatalf("closed DB GetActiveSandboxTemplate got %v, want ErrUnavailable", err)
	}
	if _, _, err := store.AcceptSandbox(ctx, sandbox.AcceptParams{
		CallerID: "caller-60", CreateKey: "ck-after-close", Request: req,
		PrepareNew: func(sandbox.CallerPolicy, *sandbox.TemplateSpec, bool, int, int) (sandbox.Sandbox, error) {
			return sandbox.Sandbox{}, nil
		},
	}); err == nil {
		t.Fatal("closed DB AcceptSandbox must fail")
	}
}
