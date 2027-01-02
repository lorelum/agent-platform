package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

	// Verify legacy container ownership, catalog profile, and audit log survived.
	ownerCtx := accounts.WithAccess(ctx, accounts.Access{ActorID: "usr-1", OwnerID: "usr-1"})
	ctr, err := store.GetContainer(ownerCtx, "ctr-legacy1")
	if err != nil || ctr.Name != "legacy-worker" || ctr.OwnerUserID != "usr-1" {
		t.Fatalf("legacy container lost or altered: %+v err=%v", ctr, err)
	}
	prof, err := store.GetCatalogProfile(ownerCtx, "prof-1")
	if err != nil || prof.Name != "default-prof" {
		t.Fatalf("legacy catalog profile lost: %+v err=%v", prof, err)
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
				PrepareNew: func(_ sandbox.CallerPolicy, _ *sandbox.TemplateSpec, _ bool, _, _ int) (sandbox.Sandbox, error) {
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

func TestSandboxMigrationPreservesLegacyOfflineRows(t *testing.T) {
	for _, version := range []int64{56, 57, 58, 59} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) { testLegacyOfflineUpgrade(t, version) })
	}
}

func testLegacyOfflineUpgrade(t *testing.T, version int64) {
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
	if _, err := migrations.UpTo(ctx, version); err != nil {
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
	if _, err := rawDB.Exec(`INSERT INTO sandbox_execs
		(exec_id, sandbox_id, caller_id, op_key, request_fingerprint, cwd, timeout_seconds, status, created_at, updated_at)
		SELECT id, id, caller_id, 'legacy-key', request_fingerprint, '/work/workspace', 30, 'unknown', created_at, updated_at FROM sandboxes`); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`UPDATE sandboxes SET pod_uid = 'legacy-pod', deadline_at = '2026-12-24T12:30:00Z'`); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`UPDATE sandboxes SET termination_reason = 'deleted_by_caller' WHERE id = '11111111-1111-4111-8111-111111111111'`); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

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
		t.Fatalf("Open() migration failed: %v", err)
	}
	defer store.Close()

	if version == 59 {
		if err := store.BootstrapSandboxCallers(ctx, func() ([]sandbox.CallerSeed, error) { return nil, nil }); err != nil {
			t.Fatal(err)
		}
		policy := sandbox.CallerPolicy{CallerID: "caller-a", MaxActive: 1, MaxQueued: 2}
		if _, _, err := store.ChangeSandboxCaller(ctx, sandbox.CallerChange{CallerID: policy.CallerID, Policy: &policy}); !errors.Is(err, sandbox.ErrCallerConflict) {
			t.Fatalf("unconfigured owner was not reserved: %v", err)
		}
	}
	rec, err := store.GetSandbox(ctx, "caller-a", "11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatalf("GetSandbox after upgrade: %v", err)
	}
	history, next, err := store.ListSandboxExecs(ctx, "caller-a", rec.ID, 20, "")
	if err != nil || len(history) != 1 || history[0].OpKey != "legacy-key" || history[0].Status != "unknown" || next != "" {
		t.Fatalf("legacy exec history: %+v %q %v", history, next, err)
	}
	if rec.DaemonExecMaxTimeoutSeconds != 3600 || rec.PodUID != "legacy-pod" || rec.CreateKey != "k-legacy-none" || rec.DeadlineAt != "2026-12-24T12:30:00Z" {
		t.Fatalf("legacy identity, deadline or daemon limit changed: %+v", rec)
	}
	if rec.Network != sandbox.NetworkNone || rec.GatewayPolicyFingerprint != "" || rec.GatewayAuthOp != sandbox.OpNeverStarted || !rec.GatewayAuthCleaned {
		t.Fatalf("legacy none row must have zero gateway cleanup obligation: %+v", rec)
	}
	applied, err := store.FinalizeSandboxTerminated(ctx, rec.ID, time.Date(2026, 12, 24, 12, 2, 0, 0, time.UTC))
	if err != nil || !applied {
		t.Fatalf("legacy none row must finalize cleanly after upgrade: applied=%v err=%v", applied, err)
	}
}

func TestSandboxB2SQLiteNetworkCASAndDequeueGuards(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	nowStr := sandbox.FormatTimestamp(now)
	deadlineStr := sandbox.FormatTimestamp(now.Add(30 * time.Minute))
	qDeadlineStr := sandbox.FormatTimestamp(now.Add(5 * time.Minute))
	dbPath := filepath.Join(t.TempDir(), "b2-guards.db")
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	seedRow := func(id, createKey, network, state, gwFP string) {
		t.Helper()
		_, err := store.db.ExecContext(ctx, `INSERT INTO sandboxes (
			id, caller_id, create_key, request_fingerprint, creation_id,
			request_defaults_json, template_name, network, resource_profile,
			template_snapshot_json, template_env_json, labels_json,
			queue_timeout_seconds, provisioning_timeout_seconds, idle_timeout_seconds, ttl_seconds,
			state, write_fenced, created_at, queue_deadline_at, dequeued_at, provisioning_deadline_at, deadline_at,
			secret_name, secret_op, secret_cleaned,
			pod_name, pod_op, pod_cleaned,
			gateway_policy_fingerprint, gateway_auth_op, gateway_auth_cleaned,
			updated_at
		) VALUES (
			?, 'caller-a', ?, 'sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', '0123456789abcdef0123456789abcdef',
			'{"resourceProfile":"standard","network":"none","queueTimeoutSeconds":300,"provisioningTimeoutSeconds":120,"idleTimeoutSeconds":300,"ttlSeconds":1800}',
			'tmpl', ?, 'standard',
			'{"name":"tmpl","platform":"linux/amd64","imageDigest":"img","daemonImageDigest":"dimg","uid":1000,"gid":1000,"defaultWorkdir":"/work/workspace","cpuMillis":2000,"memoryMiB":4096,"ephemeralStorageMiB":4096,"workVolumeMiB":4096}',
			'{}', '{}',
			300, 120, 300, 1800,
			?, 0, ?, ?, ?, ?, ?,
			?, 'never_started', 0,
			?, 'never_started', 0,
			?, 'never_started', 1,
			?
		)`,
			id, createKey, network, state, nowStr, qDeadlineStr, nowStr, deadlineStr, deadlineStr,
			"sbx-"+id+"-tls", "sbx-"+id, nullableString(gwFP), nowStr,
		)
		if err != nil {
			t.Fatalf("seed row %s (%s): %v", id, network, err)
		}
	}

	// Independently exercise each limit with an unresolved PUT ahead of a
	// gateway request. Internet-only work can still pass the blocked head.
	const debt = "33333333-3333-4333-8333-333333333301"
	const model = "33333333-3333-4333-8333-333333333302"
	const public = "33333333-3333-4333-8333-333333333303"
	seedRow(debt, debt, sandbox.NetworkGatewayOnly, sandbox.StateTerminating, "fp")
	if _, err := store.db.ExecContext(ctx, `UPDATE sandboxes SET pod_cleaned=1, secret_cleaned=1,
		gateway_auth_op='unknown', gateway_auth_cleaned=0 WHERE id=?`, debt); err != nil {
		t.Fatal(err)
	}
	seedRow(model, model, sandbox.NetworkInternetGateway, sandbox.StateQueued, "fp")
	claim := func(global, caller int, want bool) {
		t.Helper()
		ok, err := store.ClaimNextQueuedSandbox(ctx, now, global, func(_ sandbox.CallerPolicy, _ string) sandbox.DequeueDecision {
			return sandbox.DequeueDecision{Authorized: true, MaxActive: caller, GatewayPolicyFingerprint: "fp"}
		})
		if err != nil || ok != want {
			t.Fatalf("global=%d caller=%d claimed=%v want=%v err=%v", global, caller, ok, want, err)
		}
	}
	p := sandbox.CallerPolicy{CallerID: "caller-a", MaxActive: 20, MaxQueued: 20, AllowInternet: true}
	caller, _, err := store.ChangeSandboxCaller(ctx, sandbox.CallerChange{CallerID: p.CallerID, Policy: &p, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	claim(2, 2, false) // Even a permissive policy cannot start work without an active key.
	if _, _, err := store.ChangeSandboxCaller(ctx, sandbox.CallerChange{
		CallerID: p.CallerID, Revision: caller.Revision, AddDigest: &[32]byte{1},
	}); err != nil {
		t.Fatal(err)
	}
	claim(1, 2, false)
	claim(2, 1, false)
	seedRow(public, public, sandbox.NetworkInternet, sandbox.StateQueued, "")
	claim(1, 1, true)
	if row, err := store.GetSandboxInternal(ctx, public); err != nil || row.State != sandbox.StateProvisioning {
		t.Fatalf("internet-only work blocked: %s %v", row.State, err)
	}
	if err := store.MarkSandboxGatewayAuthCleaned(ctx, debt, now); err != nil {
		t.Fatal(err)
	}
	claim(2, 2, true)

	const (
		idNone    = "11111111-1111-4111-8111-111111111101"
		idNet     = "11111111-1111-4111-8111-111111111102"
		idGW      = "11111111-1111-4111-8111-111111111103"
		idNetGW   = "11111111-1111-4111-8111-111111111104"
		idUnknown = "11111111-1111-4111-8111-111111111105"
	)
	seedRow(idNone, "k-none", sandbox.NetworkNone, sandbox.StateProvisioning, "")
	seedRow(idNet, "k-net", sandbox.NetworkInternet, sandbox.StateProvisioning, "")
	seedRow(idGW, "k-gw", sandbox.NetworkGatewayOnly, sandbox.StateProvisioning, "sha256:fp-gw")
	seedRow(idNetGW, "k-net-gw", sandbox.NetworkInternetGateway, sandbox.StateProvisioning, "sha256:fp-gw")
	seedRow(idUnknown, "k-unk", "unknown-mode", sandbox.StateProvisioning, "")

	for _, tc := range []struct {
		id             string
		gateway, valid bool
	}{
		{idNone, false, true}, {idNet, false, true}, {idGW, true, true}, {idNetGW, true, true}, {idUnknown, false, false},
	} {
		registered, err := store.BeginGatewayAuthRegister(ctx, tc.id, "gw-inst-1", "abcd", now)
		if err != nil || registered != tc.gateway {
			t.Fatalf("register %s: %v, %v", tc.id, registered, err)
		}
		started, err := store.BeginSecretCreate(ctx, tc.id, now)
		if err != nil || started != (tc.valid && !tc.gateway) {
			t.Fatalf("before confirmation %s: %v, %v", tc.id, started, err)
		}
		if started {
			continue
		}
		if tc.gateway {
			if err := store.ConfirmGatewayAuthRegister(ctx, tc.id, "gw-inst-1", now); err != nil {
				t.Fatal(err)
			}
		} else if _, err := store.db.ExecContext(ctx, `UPDATE sandboxes SET gateway_auth_op = 'succeeded' WHERE id = ?`, tc.id); err != nil {
			t.Fatal(err)
		}
		if ok, err := store.BeginSecretCreate(ctx, tc.id, now); err != nil || ok != tc.valid {
			t.Fatalf("after confirmation %s: %v, %v", tc.id, ok, err)
		}
	}

	for id, want := range map[string]string{
		"11111111-1111-4111-8111-111111111106": sandbox.ReasonGatewayCapacityExhausted,
		"11111111-1111-4111-8111-111111111107": sandbox.ReasonCancelledDuringProvisioning,
	} {
		seedRow(id, id, sandbox.NetworkGatewayOnly, sandbox.StateProvisioning, "sha256:fp-gw")
		if ok, err := store.BeginGatewayAuthRegister(ctx, id, "gw-inst-1", "abcd", now); err != nil || !ok {
			t.Fatalf("begin registration: %v %v", ok, err)
		}
		if want == sandbox.ReasonCancelledDuringProvisioning {
			if _, _, err := store.RequestDeleteSandbox(ctx, "caller-a", id, now); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.RejectGatewayAuthRegister(ctx, id, sandbox.ReasonGatewayCapacityExhausted, now); err != nil {
			t.Fatal(err)
		}
		row, err := store.GetSandboxInternal(ctx, id)
		if err != nil || row.State != sandbox.StateTerminating || row.TerminationReason != want || !row.GatewayAuthCleaned {
			t.Fatalf("registration rejection: state=%s reason=%s cleaned=%v err=%v", row.State, row.TerminationReason, row.GatewayAuthCleaned, err)
		}
	}

	// ClaimNextQueuedSandbox: skips unknown network and enforces gateway policy fingerprint on internet-gateway.
	const (
		qUnknown  = "22222222-2222-4222-8222-222222222201"
		qNetGWMis = "22222222-2222-4222-8222-222222222202"
		qNetOK    = "22222222-2222-4222-8222-222222222203"
		qNetGWOK  = "22222222-2222-4222-8222-222222222204"
	)
	seedRow(qUnknown, "qk-unk", "unknown-mode", sandbox.StateQueued, "")
	seedRow(qNetGWMis, "qk-mis", sandbox.NetworkInternetGateway, sandbox.StateQueued, "sha256:stale-fp")
	seedRow(qNetOK, "qk-net", sandbox.NetworkInternet, sandbox.StateQueued, "")
	seedRow(qNetGWOK, "qk-ngw", sandbox.NetworkInternetGateway, sandbox.StateQueued, "sha256:cur-fp")

	policy := func(_ sandbox.CallerPolicy, network string) sandbox.DequeueDecision {
		fp := ""
		if network == sandbox.NetworkInternetGateway {
			fp = "sha256:cur-fp"
		}
		return sandbox.DequeueDecision{Authorized: true, MaxActive: 20, GatewayPolicyFingerprint: fp}
	}
	for range 3 {
		_, err := store.ClaimNextQueuedSandbox(ctx, now, 20, policy)
		if err != nil {
			t.Fatal(err)
		}
	}
	for id, wantState := range map[string]string{
		qUnknown:  sandbox.StateQueued,
		qNetGWMis: sandbox.StateQueued,
		qNetOK:    sandbox.StateProvisioning,
		qNetGWOK:  sandbox.StateProvisioning,
	} {
		rec, err := store.GetSandboxInternal(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if rec.State != wantState {
			t.Fatalf("queued sandbox %s state = %s, want %s", id, rec.State, wantState)
		}
	}
}
