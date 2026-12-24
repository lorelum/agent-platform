package k8s

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

type trialCleanupState struct {
	sandboxID        string
	secretUID        string
	secretUncertain  bool
	podUID           string
	podUncertain     bool
	pollInterval     time.Duration
	maxConsecErrors  int
}

type trialCleanupReport struct {
	podDeleted       bool
	podConfirmedGone bool
	secretDeleted    bool
	secretGone       bool
	uncertainNotice  string
	err              error
}

// reclaimSandboxTrial executes the single unified cleanup path (with its own
// independent deadline) for both normal completion and failure paths:
//  1. Resolves original UID+ownership when creation was Unknown/AlreadyExists.
//  2. Deletes Pod by Preconditions.UID and confirms Pod disappearance BEFORE deleting Secret.
//  3. Deletes Secret by Preconditions.UID and confirms Secret disappearance.
//  4. Never deletes mismatched UID/unowned objects, never loops forever on errors,
//     and never treats a single NotFound after an Unknown create as proof no late object exists.
func reclaimSandboxTrial(adapter *SandboxAdapter, deadline time.Duration, st trialCleanupState) trialCleanupReport {
	var rep trialCleanupReport
	if deadline <= 0 {
		deadline = 45 * time.Second
	}
	if st.pollInterval <= 0 {
		st.pollInterval = 250 * time.Millisecond
	}
	if st.maxConsecErrors <= 0 {
		st.maxConsecErrors = 3
	}

	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	// Step 1: Resolve Pod UID if Pod creation was uncertain/AlreadyExists.
	podUID := st.podUID
	if podUID == "" && st.podUncertain {
		obs, err := adapter.GetSandboxPodForCleanup(ctx, st.sandboxID)
		if err != nil {
			rep.err = fmt.Errorf("inspect uncertain Pod %s: %w", SandboxPodName(st.sandboxID), err)
			return rep
		}
		if obs.Exists {
			if !obs.Owned {
				rep.err = fmt.Errorf("refusing to touch unowned Pod %s (uid=%s)", obs.Name, obs.UID)
				return rep
			}
			podUID = obs.UID
		} else {
			// Single NotFound after Unknown create cannot exclude a late apiserver creation.
			rep.uncertainNotice = fmt.Sprintf("Pod create was unknown and single lookup returned NotFound; verify no late Pod %s remains", SandboxPodName(st.sandboxID))
		}
	}

	// Step 2: Delete Pod by exact UID and confirm it is gone BEFORE touching Secret.
	if podUID != "" {
		delPod := adapter.DeleteSandboxPod(ctx, st.sandboxID, podUID)
		if delPod.Outcome != OutcomeSucceeded {
			rep.err = fmt.Errorf("delete Pod %s (uid=%s, outcome=%s): %w", SandboxPodName(st.sandboxID), podUID, delPod.Outcome, delPod.Err)
			return rep
		}
		rep.podDeleted = true
		if delPod.Gone {
			rep.podConfirmedGone = true
		} else {
			if err := waitObjectGone(ctx, st.pollInterval, st.maxConsecErrors, func(c context.Context) (bool, error) {
				obs, err := adapter.GetSandboxPodForCleanup(c, st.sandboxID)
				if err != nil {
					return false, err
				}
				return !obs.Exists || obs.UID != podUID, nil
			}); err != nil {
				rep.err = fmt.Errorf("confirm Pod %s (uid=%s) vanished before Secret cleanup: %w", SandboxPodName(st.sandboxID), podUID, err)
				return rep
			}
			rep.podConfirmedGone = true
		}
	} else {
		rep.podConfirmedGone = !st.podUncertain
	}

	// Never delete Secret while original Pod is not confirmed gone (or while Pod create is still uncertain and Pod might still start).
	if st.podUncertain && podUID == "" {
		// Still inspect Secret so caller knows exact residual state, but report uncertain notice as failure.
		if st.secretUID == "" && st.secretUncertain {
			rep.err = fmt.Errorf("%s; Secret %s also uncertain and requires manual verification", rep.uncertainNotice, SandboxSecretName(st.sandboxID))
			return rep
		}
		// If Secret exists and Pod never got a UID, do not delete Secret blindly without confirming no late Pod; surface residual clearly.
		rep.err = fmt.Errorf("%s; retained Secret %s (uid=%s) until late Pod absence is confirmed", rep.uncertainNotice, SandboxSecretName(st.sandboxID), st.secretUID)
		return rep
	}

	// Step 3: Resolve Secret UID if Secret creation was uncertain/AlreadyExists.
	secUID := st.secretUID
	if secUID == "" && st.secretUncertain {
		obs, err := adapter.GetSandboxSecretForCleanup(ctx, st.sandboxID)
		if err != nil {
			rep.err = fmt.Errorf("inspect uncertain Secret %s: %w", SandboxSecretName(st.sandboxID), err)
			return rep
		}
		if obs.Exists {
			if !obs.Owned {
				rep.err = fmt.Errorf("refusing to touch unowned Secret %s (uid=%s)", obs.Name, obs.UID)
				return rep
			}
			secUID = obs.UID
		} else {
			rep.uncertainNotice = fmt.Sprintf("Secret create was unknown and single lookup returned NotFound; verify no late Secret %s remains", SandboxSecretName(st.sandboxID))
			rep.err = errors.New(rep.uncertainNotice)
			return rep
		}
	}

	// Step 4: Delete Secret by exact UID and confirm Secret vanished.
	if secUID != "" {
		delSec := adapter.DeleteSandboxSecret(ctx, st.sandboxID, secUID)
		if delSec.Outcome != OutcomeSucceeded {
			rep.err = fmt.Errorf("delete Secret %s (uid=%s, outcome=%s): %w", SandboxSecretName(st.sandboxID), secUID, delSec.Outcome, delSec.Err)
			return rep
		}
		rep.secretDeleted = true
		if delSec.Gone {
			rep.secretGone = true
		} else {
			if err := waitObjectGone(ctx, st.pollInterval, st.maxConsecErrors, func(c context.Context) (bool, error) {
				obs, err := adapter.GetSandboxSecretForCleanup(c, st.sandboxID)
				if err != nil {
					return false, err
				}
				return !obs.Exists || obs.UID != secUID, nil
			}); err != nil {
				rep.err = fmt.Errorf("confirm Secret %s (uid=%s) vanished: %w", SandboxSecretName(st.sandboxID), secUID, err)
				return rep
			}
			rep.secretGone = true
		}
	} else {
		rep.secretGone = true
	}

	return rep
}

func waitObjectGone(ctx context.Context, interval time.Duration, maxConsecErrors int, check func(context.Context) (bool, error)) error {
	consecErrs := 0
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		gone, err := check(ctx)
		if err == nil {
			consecErrs = 0
			if gone {
				return nil
			}
		} else {
			consecErrs++
			if consecErrs >= maxConsecErrors {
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
	now := time.Now().UTC()
	deadlineAt := now.Add(10 * time.Minute)
	const idleTimeoutSec = 300

	cleanupState := trialCleanupState{sandboxID: sandboxID, pollInterval: 500 * time.Millisecond, maxConsecErrors: 3}
	cleaned := false
	defer func() {
		if cleaned {
			return
		}
		rep := reclaimSandboxTrial(adapter, 60*time.Second, cleanupState)
		if rep.err != nil {
			t.Errorf("failure-path reclaim failed for sandboxId=%s (pod=%s secret=%s): %v", sandboxID, SandboxPodName(sandboxID), SandboxSecretName(sandboxID), rep.err)
		}
	}()

	secRes := adapter.CreateSandboxSecret(ctx, sandboxID, deadlineAt)
	switch secRes.Outcome {
	case OutcomeSucceeded:
		cleanupState.secretUID = secRes.UID
	case OutcomeUnknown, OutcomeAlreadyExists:
		cleanupState.secretUncertain = true
		t.Fatalf("CreateSandboxSecret uncertain (%s) for %s: %v", secRes.Outcome, secRes.Name, secRes.Err)
	default:
		t.Fatalf("CreateSandboxSecret failed (%s): %v", secRes.Outcome, secRes.Err)
	}

	spec := SandboxPodSpec{
		SandboxID:                  sandboxID,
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
	podRes := adapter.CreateSandboxPod(ctx, spec)
	switch podRes.Outcome {
	case OutcomeSucceeded:
		cleanupState.podUID = podRes.UID
	case OutcomeUnknown, OutcomeAlreadyExists:
		cleanupState.podUncertain = true
		t.Fatalf("CreateSandboxPod uncertain (%s) for %s: %v", podRes.Outcome, podRes.Name, podRes.Err)
	default:
		t.Fatalf("CreateSandboxPod failed (%s): %v", podRes.Outcome, podRes.Err)
	}

	expect := SandboxReadyExpectation{
		SandboxID:          sandboxID,
		PodUID:             podRes.UID,
		DeadlineAt:         deadlineAt,
		IdleTimeoutSeconds: idleTimeoutSec,
	}
	var ready daemonv1.ReadyResponse
	consecK8sErrs := 0
	for {
		obs, err := adapter.GetSandboxPod(ctx, sandboxID)
		if err != nil {
			consecK8sErrs++
			if consecK8sErrs >= 5 {
				t.Fatalf("GetSandboxPod failed 5 times consecutively: %v", err)
			}
		} else {
			consecK8sErrs = 0
			if obs.Exists && obs.ContainerTerminated {
				t.Fatalf("sandbox container terminated before ready: reason=%s exit=%d", obs.TerminationReason, obs.ExitCode)
			}
			if obs.Exists && obs.Owned && obs.UID == podRes.UID && obs.Phase == PodPhaseRunning && !obs.Deleting && obs.IP != "" {
				ready, err = adapter.VerifySandboxReady(ctx, expect)
				if err == nil {
					break
				}
				if errors.Is(err, ErrSandboxTLSIdentity) || errors.Is(err, ErrSandboxIdentityInvalid) {
					t.Fatalf("VerifySandboxReady rejected identity/contract: %v", err)
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for sandbox ready: %v", ctx.Err())
		case <-time.After(time.Second):
		}
	}
	t.Logf("ready verified: sandboxId=%s podUid=%s daemonVersion=%s workRoot=%s", ready.SandboxID, ready.PodUID, ready.DaemonVersion, ready.WorkRoot)

	// Re-initialize a fresh CP client/adapter to verify restart reconnect.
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
	st, err := adapter2.GetSandboxDaemonStatus(ctx, sandboxID, podRes.UID)
	if err != nil || st.Lifecycle != daemonv1.LifecycleRunning {
		t.Fatalf("reconnected GetSandboxDaemonStatus: st=%+v err=%v", st, err)
	}

	if _, err := adapter2.StopSandboxDaemon(ctx, sandboxID, podRes.UID, daemonv1.StopRequest{Reason: daemonv1.StopReasonDeletedByCaller}); err != nil {
		t.Fatalf("StopSandboxDaemon: %v", err)
	}

	rep := reclaimSandboxTrial(adapter2, 60*time.Second, cleanupState)
	cleaned = true
	if rep.err != nil || !rep.podConfirmedGone || !rep.secretGone {
		t.Fatalf("unified reclaim incomplete: %+v", rep)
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
