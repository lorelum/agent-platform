package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

func TestSandboxMigrationPreservesLegacyResourcesAndOwnership(t *testing.T) {
	ctx := context.Background()
	srcPath := filepath.Join(t.TempDir(), "legacy-v53.db")
	rawDB, err := sql.Open("sqlite", srcPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	migrations, err := migrationProvider(rawDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 53); err != nil {
		t.Fatal(err)
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := rawDB.Exec(q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO accounts (id, username, password_hash, admin, enabled, credential_revision) VALUES ('usr-1', 'owner1', '$2a$10$hashplaceholder', 0, 1, 1)`)
	mustExec(`INSERT INTO containers (id, name, framework, status, owner_user_id) VALUES ('ctr-legacy1', 'legacy-worker', 'codex', 'running', 'usr-1')`)
	mustExec(`INSERT INTO catalog_profiles (id, framework, name, data_json, owner_user_id) VALUES ('prof-1', 'codex', 'default-prof', '{}', 'usr-1')`)
	mustExec(`INSERT INTO executions (id, caller_id, idempotency_key, request_hash, environment_name, environment_image, runtime_image, protocols, models, max_requests, max_concurrent, input_sha256, input_bytes, reserved_artifact_bytes, created_at, call_snapshot, dependencies, cp_image) VALUES ('exe-1', 'legacy-exec-caller', 'k-old', 'h1', 'env1', 'img1', 'rt1', '["responses"]', '["m1"]', 10, 1, 'sha', 12, 100, '2026-12-20T00:00:00Z', '{}', '[]', 'cp1')`)
	mustExec(`INSERT INTO audit_logs (id, who, action, target, detail_json) VALUES ('aud-1', 'usr-1', 'container.create', 'container:ctr-legacy1', '{"ok":true}')`)
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Copy the pre-00054 DB and open it through the real production Open() migration path.
	copyPath := filepath.Join(t.TempDir(), "upgraded.db")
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

	// Verify legacy container ownership, catalog profile, execution history, and audit log survived.
	ownerCtx := accounts.WithAccess(ctx, accounts.Access{ActorID: "usr-1", OwnerID: "usr-1"})
	ctr, err := store.GetContainer(ownerCtx, "ctr-legacy1")
	if err != nil || ctr.Name != "legacy-worker" || ctr.OwnerUserID != "usr-1" {
		t.Fatalf("legacy container lost or altered: %+v err=%v", ctr, err)
	}
	prof, err := store.GetCatalogProfile(ownerCtx, "prof-1")
	if err != nil || prof.Name != "default-prof" {
		t.Fatalf("legacy catalog profile lost: %+v err=%v", prof, err)
	}
	ex, err := store.GetExecution(ctx, "legacy-exec-caller", "exe-1")
	if err != nil || ex.EnvironmentName != "env1" {
		t.Fatalf("legacy execution lost: %+v err=%v", ex, err)
	}
	var auditCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE id = 'aud-1' AND who = 'usr-1'`).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("legacy audit history lost: count=%d err=%v", auditCount, err)
	}

	// Verify new sandboxes table works under concurrent WAL multi-connection admission.
	req := sandbox.CreateRequest{Template: "ubuntu-node-offline"}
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
	nowStr := sandbox.FormatTimestamp(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	qDeadlineStr := sandbox.FormatTimestamp(time.Date(2026, 12, 24, 12, 5, 0, 0, time.UTC))

	const workers = 8
	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		createdCnt  int
		observedIDs = map[string]struct{}{}
	)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "11111111-1111-4111-8111-11111111111" + string(rune('0'+idx))
			rec, created, err := store.AcceptSandbox(ctx, sandbox.AcceptParams{
				CallerID:  "caller-a",
				CreateKey: "concurrent-key-1",
				Request:   req,
				PrepareNew: func(_, _ int) (sandbox.Sandbox, error) {
					return sandbox.Sandbox{
						ID:                 id,
						CallerID:           "caller-a",
						CreateKey:          "concurrent-key-1",
						RequestFingerprint: fp,
						CreationID:         "0123456789abcdef0123456789abcdef",
						RequestDefaults:    defaults,
						TemplateName:       "ubuntu-node-offline",
						Network:            sandbox.NetworkNone,
						ResourceProfile:    sandbox.ResourceProfileStandard,
						TemplateSnapshot: sandbox.TemplateSnapshot{
							Name:              "ubuntu-node-offline",
							Platform:          sandbox.PlatformLinuxAMD64,
							ImageDigest:       "registry.example.internal/sandbox/ubuntu@sha256:1111111111111111111111111111111111111111111111111111111111111111",
							DaemonImageDigest: "registry.example.internal/ap/daemon@sha256:2222222222222222222222222222222222222222222222222222222222222222",
							UID:               1000,
							GID:               1000,
							DefaultWorkdir:    "/work/workspace",
							CPUMillis:         2000,
							MemoryMiB:         4096,
						},
						QueueTimeoutSeconds:        300,
						ProvisioningTimeoutSeconds: 120,
						IdleTimeoutSeconds:         300,
						TTLSeconds:                 1800,
						CreatedAt:                  nowStr,
						QueueDeadlineAt:            qDeadlineStr,
						SecretName:                 "sbx-" + id + "-tls",
						PodName:                    "sbx-" + id,
						UpdatedAt:                  nowStr,
					}, nil
				},
			})
			if err != nil {
				t.Errorf("concurrent AcceptSandbox %d failed: %v", idx, err)
				return
			}
			mu.Lock()
			if created {
				createdCnt++
			}
			observedIDs[rec.ID] = struct{}{}
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if createdCnt != 1 || len(observedIDs) != 1 {
		t.Fatalf("concurrent idempotency broken: createdCnt=%d distinctIDs=%d", createdCnt, len(observedIDs))
	}
}

func TestSandboxMigration00057PreservesLegacyOfflineRowsWithZeroGatewayObligation(t *testing.T) {
	ctx := context.Background()
	srcPath := filepath.Join(t.TempDir(), "pre-b1-v56.db")
	rawDB, err := sql.Open("sqlite", srcPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	migrations, err := migrationProvider(rawDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 56); err != nil {
		t.Fatal(err)
	}

	if _, err := rawDB.Exec(`INSERT INTO sandboxes (
		id, caller_id, create_key, request_fingerprint, creation_id,
		request_defaults_json, template_name, network, resource_profile,
		template_snapshot_json, template_env_json, labels_json,
		queue_timeout_seconds, provisioning_timeout_seconds, idle_timeout_seconds, ttl_seconds,
		state, write_fenced, created_at, queue_deadline_at,
		secret_name, secret_op, secret_cleaned,
		pod_name, pod_op, pod_cleaned, updated_at
	) VALUES (
		'11111111-1111-4111-8111-111111111111', 'caller-a', 'k-legacy-none', 'sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', '0123456789abcdef0123456789abcdef',
		'{"resourceProfile":"standard","network":"none","queueTimeoutSeconds":300,"provisioningTimeoutSeconds":120,"idleTimeoutSeconds":300,"ttlSeconds":1800}',
		'ubuntu-node-offline', 'none', 'standard',
		'{"name":"ubuntu-node-offline","platform":"linux/amd64","imageDigest":"img","daemonImageDigest":"dimg","uid":1000,"gid":1000,"defaultWorkdir":"/work/workspace","cpuMillis":2000,"memoryMiB":4096,"ephemeralStorageMiB":4096,"workVolumeMiB":4096}',
		'{}', '{}',
		300, 120, 300, 1800,
		'terminating', 0, '2026-12-24T12:00:00Z', '2026-12-24T12:05:00Z',
		'sbx-11111111-1111-4111-8111-111111111111-tls', 'succeeded', 1,
		'sbx-11111111-1111-4111-8111-111111111111', 'succeeded', 1, '2026-12-24T12:01:00Z'
	)`); err != nil {
		t.Fatalf("seed v56 sandbox: %v", err)
	}
	if _, err := rawDB.Exec(`UPDATE sandboxes SET termination_reason = 'deleted_by_caller' WHERE id = '11111111-1111-4111-8111-111111111111'`); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	copyPath := filepath.Join(t.TempDir(), "upgraded-v57.db")
	rawBytes, err := os.ReadFile(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, rawBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := Open(ctx, copyPath)
	if err != nil {
		t.Fatalf("Open() migration v56->v57 failed: %v", err)
	}
	defer store.Close()

	rec, err := store.GetSandbox(ctx, "caller-a", "11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatalf("GetSandbox after upgrade: %v", err)
	}
	if rec.Network != sandbox.NetworkNone || rec.GatewayPolicyFingerprint != "" || rec.GatewayAuthOp != sandbox.OpNeverStarted || !rec.GatewayAuthCleaned {
		t.Fatalf("legacy none row must have zero gateway cleanup obligation: %+v", rec)
	}
	applied, err := store.FinalizeSandboxTerminated(ctx, rec.ID, time.Date(2026, 12, 24, 12, 2, 0, 0, time.UTC))
	if err != nil || !applied {
		t.Fatalf("legacy none row must finalize cleanly after v57 upgrade: applied=%v err=%v", applied, err)
	}
}
