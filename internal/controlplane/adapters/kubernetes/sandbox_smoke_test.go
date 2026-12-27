package k8s

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
)

const reclaimMaxConsecErrors = 3

type sandboxReclaimTarget struct {
	sandboxID     string
	podUID        string
	podUnknown    bool // true ONLY after sandbox.OpUnknown; NEVER set on AlreadyExists
	secretUID     string
	secretUnknown bool // true ONLY after sandbox.OpUnknown; NEVER set on AlreadyExists
	pollInterval  time.Duration
}

// reclaimSandboxTrial executes the single bounded cleanup path:
//  1. Resolves UID+ownership only if creation returned sandbox.OpUnknown (never touches AlreadyExists).
//  2. Deletes Pod by Preconditions.UID and confirms disappearance BEFORE touching Secret.
//  3. Deletes Secret by Preconditions.UID and confirms disappearance.
func reclaimSandboxTrial(adapter *SandboxAdapter, deadline time.Duration, target sandboxReclaimTarget) error {
	if deadline <= 0 {
		deadline = 45 * time.Second
	}
	if target.pollInterval <= 0 {
		target.pollInterval = 250 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	if err := reclaimOneObject(ctx, "Pod", SandboxPodName(target.sandboxID), target.podUID, target.podUnknown, target.pollInterval,
		func(c context.Context) (bool, bool, string, error) {
			obs, err := adapter.GetPodForCleanup(c, target.sandboxID)
			return obs.Exists, obs.Owned, obs.UID, err
		},
		func(c context.Context, uid string) sandbox.DeleteResult {
			return adapter.DeletePod(c, target.sandboxID, uid)
		},
	); err != nil {
		return err
	}

	return reclaimOneObject(ctx, "Secret", SandboxSecretName(target.sandboxID), target.secretUID, target.secretUnknown, target.pollInterval,
		func(c context.Context) (bool, bool, string, error) {
			obs, err := adapter.GetSecretForCleanup(c, target.sandboxID)
			return obs.Exists, obs.Owned, obs.UID, err
		},
		func(c context.Context, uid string) sandbox.DeleteResult {
			return adapter.DeleteSecret(c, target.sandboxID, uid)
		},
	)
}

func reclaimOneObject(
	ctx context.Context,
	kind, name, uid string,
	createUnknown bool,
	pollInterval time.Duration,
	get func(context.Context) (exists, owned bool, uid string, err error),
	del func(context.Context, string) sandbox.DeleteResult,
) error {
	if uid == "" {
		if !createUnknown {
			return nil
		}
		exists, owned, foundUID, err := get(ctx)
		if err != nil {
			return fmt.Errorf("inspect unknown %s %s: %w", kind, name, err)
		}
		if !exists {
			return fmt.Errorf("%s %s create was unknown and lookup returned NotFound; verify no late object remains", kind, name)
		}
		if !owned {
			return fmt.Errorf("refusing to delete unowned %s %s (uid=%s)", kind, name, foundUID)
		}
		uid = foundUID
	}

	res := del(ctx, uid)
	if res.Outcome != sandbox.OpSucceeded {
		return fmt.Errorf("delete %s %s (uid=%s, outcome=%s): %w", kind, name, uid, res.Outcome, res.Err)
	}
	if res.Gone {
		return nil
	}
	if err := waitBounded(ctx, pollInterval, reclaimMaxConsecErrors, func(c context.Context) (bool, error) {
		exists, _, curUID, err := get(c)
		if err != nil {
			return false, err
		}
		return !exists || curUID != uid, nil
	}); err != nil {
		return fmt.Errorf("confirm %s %s (uid=%s) vanished: %w", kind, name, uid, err)
	}
	return nil
}

// errWaitAbort signals a fatal condition inside waitBounded that must stop polling immediately.
type errWaitAbort struct{ err error }

func (e errWaitAbort) Error() string { return e.err.Error() }
func (e errWaitAbort) Unwrap() error { return e.err }

func waitBounded(ctx context.Context, interval time.Duration, maxConsecErrs int, check func(context.Context) (bool, error)) error {
	consecErrs := 0
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		done, err := check(ctx)
		if err == nil {
			consecErrs = 0
			if done {
				return nil
			}
		} else {
			var abort errWaitAbort
			if errors.As(err, &abort) {
				return abort.err
			}
			consecErrs++
			if consecErrs >= maxConsecErrs {
				return fmt.Errorf("aborted after %d consecutive lookup errors: %w", consecErrs, err)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// TestSandboxA2LiveSmoke is the explicit opt-in cluster smoke entry exercising the
// full A2 startup/handshake/reconnect/stop/UID-reclaim path against a real cluster.
func TestSandboxA2LiveSmoke(t *testing.T) {
	if os.Getenv("AP_SANDBOX_A2_LIVE_SMOKE") != "1" {
		t.Skip("set AP_SANDBOX_A2_LIVE_SMOKE=1 to run live cluster A2 startup/cleanup smoke")
	}

	apiURL := os.Getenv("AP_SANDBOX_K8S_API_URL")
	auth := ClientAuth{
		BearerToken:     os.Getenv("AP_SANDBOX_K8S_TOKEN"),
		BearerTokenFile: os.Getenv("AP_SANDBOX_K8S_TOKEN_FILE"),
	}
	caFile := os.Getenv("AP_SANDBOX_K8S_CA_FILE")
	cpNS := envDefault("AP_SANDBOX_CP_NAMESPACE", "agent-platform")
	execNS := envDefault("AP_SANDBOX_EXEC_NAMESPACE", "ap-sandbox")
	templateImg := os.Getenv("AP_SANDBOX_TEMPLATE_IMAGE")
	daemonImg := os.Getenv("AP_SANDBOX_DAEMON_IMAGE")
	uid, err := parseStrictPositiveInt64Env("AP_SANDBOX_UID", 1000)
	if err != nil {
		t.Fatal(err)
	}
	gid, err := parseStrictPositiveInt64Env("AP_SANDBOX_GID", 1000)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client, err := NewClient(apiURL, auth, caFile, cpNS)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	adapter, err := client.NewSandboxAdapter(execNS)
	if err != nil {
		t.Fatalf("NewSandboxAdapter: %v", err)
	}
	refs := SandboxTLSRefs{
		ServerCASecret: envDefault("AP_SANDBOX_SERVER_CA_SECRET", DefaultSandboxServerCASecret),
		ClientSecret:   envDefault("AP_SANDBOX_CLIENT_SECRET", DefaultSandboxClientSecret),
	}
	if err := adapter.ConfigureSandboxTLS(ctx, refs); err != nil {
		t.Fatalf("ConfigureSandboxTLS: %v", err)
	}

	sandboxID := randomUUIDv4(t)
	creationID := strings.ReplaceAll(randomUUIDv4(t), "-", "")
	now := time.Now().UTC()
	deadlineAt := now.Add(10 * time.Minute)
	const idleTimeoutSec = 300

	// Single unified t.Cleanup handles both normal completion and failure paths.
	target := sandboxReclaimTarget{sandboxID: sandboxID, pollInterval: 500 * time.Millisecond}
	reclaimAdapter := adapter
	t.Cleanup(func() {
		if err := reclaimSandboxTrial(reclaimAdapter, 60*time.Second, target); err != nil {
			t.Errorf("reclaim failed for sandboxId=%s (pod=%s secret=%s): %v",
				sandboxID, SandboxPodName(sandboxID), SandboxSecretName(sandboxID), err)
		}
	})

	secRes := adapter.CreateSecret(ctx, sandboxID, creationID, deadlineAt, "")
	switch secRes.Outcome {
	case sandbox.OpSucceeded:
		target.secretUID = secRes.UID
	case sandbox.OpUnknown:
		target.secretUnknown = true
		t.Fatalf("CreateSandboxSecret outcome unknown for %s: %v", secRes.Name, secRes.Err)
	case sandbox.OpAlreadyExists:
		// AlreadyExists is NOT proof this smoke run created the object; leave untouched.
		t.Fatalf("unexpected pre-existing Secret %s (refusing to claim or delete): %v", secRes.Name, secRes.Err)
	default:
		t.Fatalf("CreateSandboxSecret failed (%s): %v", secRes.Outcome, secRes.Err)
	}

	spec := sandbox.PodSpec{
		SandboxID:                  sandboxID,
		CreationID:                 creationID,
		TemplateImage:              templateImg,
		DaemonImage:                daemonImg,
		UID:                        uid,
		GID:                        gid,
		DeadlineAt:                 deadlineAt,
		IdleTimeoutSeconds:         idleTimeoutSec,
		CPURequestMillis:           250,
		CPULimitMillis:             1000,
		MemoryRequestMiB:           256,
		MemoryLimitMiB:             1024,
		EphemeralStorageRequestMiB: 512,
		EphemeralStorageLimitMiB:   2048,
		WorkVolumeMiB:              1024,
		DaemonStateMiB:             256,
	}
	podRes := adapter.CreatePod(ctx, spec)
	switch podRes.Outcome {
	case sandbox.OpSucceeded:
		target.podUID = podRes.UID
	case sandbox.OpUnknown:
		target.podUnknown = true
		t.Fatalf("CreatePod outcome unknown for %s: %v", podRes.Name, podRes.Err)
	case sandbox.OpAlreadyExists:
		// AlreadyExists is NOT proof this smoke run created the object; leave untouched.
		t.Fatalf("unexpected pre-existing Pod %s (refusing to claim or delete): %v", podRes.Name, podRes.Err)
	default:
		t.Fatalf("CreatePod failed (%s): %v", podRes.Outcome, podRes.Err)
	}

	expect := sandbox.ReadyExpectation{
		SandboxID:          sandboxID,
		PodUID:             podRes.UID,
		DeadlineAt:         deadlineAt,
		IdleTimeoutSeconds: idleTimeoutSec,
	}
	var ready daemonv1.ReadyResponse
	if err := waitBounded(ctx, time.Second, 5, func(c context.Context) (bool, error) {
		obs, err := adapter.GetPod(c, sandboxID)
		if err != nil {
			return false, err
		}
		if obs.Exists && obs.ContainerTerminated {
			return false, errWaitAbort{fmt.Errorf("sandbox container terminated before ready: reason=%s exit=%d", obs.TerminationReason, obs.ExitCode)}
		}
		if !obs.Exists || !obs.Owned || obs.UID != podRes.UID || obs.Phase != sandbox.PodPhaseRunning || obs.Deleting || obs.IP == "" {
			return false, nil
		}
		resp, err := adapter.VerifyReady(c, expect)
		if err == nil {
			ready = resp
			return true, nil
		}
		if errors.Is(err, sandbox.ErrRuntimeTLSIdentity) || errors.Is(err, sandbox.ErrRuntimeIdentityInvalid) {
			return false, errWaitAbort{fmt.Errorf("VerifyReady rejected identity/contract: %w", err)}
		}
		return false, nil
	}); err != nil {
		t.Fatalf("wait sandbox ready: %v", err)
	}
	t.Logf("ready verified: sandboxId=%s podUid=%s daemonVersion=%s workRoot=%s", ready.SandboxID, ready.PodUID, ready.DaemonVersion, ready.WorkRoot)

	// Re-initialize a fresh CP client/adapter to verify restart reconnect and reclaim via it.
	client2, err := NewClient(apiURL, auth, caFile, cpNS)
	if err != nil {
		t.Fatalf("reinit NewClient: %v", err)
	}
	adapter2, err := client2.NewSandboxAdapter(execNS)
	if err != nil {
		t.Fatalf("reinit NewSandboxAdapter: %v", err)
	}
	if err := adapter2.ConfigureSandboxTLS(ctx, refs); err != nil {
		t.Fatalf("reinit ConfigureSandboxTLS: %v", err)
	}
	reclaimAdapter = adapter2

	st, err := adapter2.GetDaemonStatus(ctx, sandboxID, podRes.UID)
	if err != nil || st.Lifecycle != daemonv1.LifecycleRunning {
		t.Fatalf("reconnected GetDaemonStatus: st=%+v err=%v", st, err)
	}
	if _, err := adapter2.StopDaemon(ctx, sandboxID, podRes.UID, daemonv1.StopRequest{Reason: daemonv1.StopReasonDeletedByCaller}); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
}

func envDefault(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func parseStrictPositiveInt64Env(k string, def int64) (int64, error) {
	v := os.Getenv(k)
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid %s=%q: must be a positive integer", k, v)
	}
	return n, nil
}

func randomUUIDv4(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
