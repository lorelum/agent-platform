package k8s

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// TestSandboxA2LiveSmoke is the explicit opt-in cluster smoke entry exercising the
// full A2 startup/handshake/reconnect/stop/UID-reclaim path against a real cluster.
//
// Required env when AP_SANDBOX_A2_LIVE_SMOKE=1:
//   - AP_SANDBOX_K8S_API_URL
//   - AP_SANDBOX_K8S_TOKEN (or AP_SANDBOX_K8S_TOKEN_FILE)
//   - AP_SANDBOX_K8S_CA_FILE (optional)
//   - AP_SANDBOX_CP_NAMESPACE (default: agent-platform)
//   - AP_SANDBOX_EXEC_NAMESPACE (default: ap-sandbox)
//   - AP_SANDBOX_TEMPLATE_IMAGE (pinned linux/amd64 @sha256 digest)
//   - AP_SANDBOX_DAEMON_IMAGE   (pinned linux/amd64 @sha256 digest)
//   - AP_SANDBOX_UID / AP_SANDBOX_GID (optional, default 1000)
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
	uid := envInt64Default("AP_SANDBOX_UID", 1000)
	gid := envInt64Default("AP_SANDBOX_GID", 1000)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client, err := NewClient(apiURL, auth, caFile, cpNS)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	adapter, err := client.NewSandboxAdapter(execNS, SandboxLimiterConfig{})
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

	secRes := adapter.CreateSandboxSecret(ctx, sandboxID, deadlineAt)
	if secRes.Outcome != OutcomeSucceeded || secRes.UID == "" {
		t.Fatalf("CreateSandboxSecret: %+v", secRes)
	}
	var podUID string
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cleanCancel()
		if podUID != "" {
			_ = adapter.DeleteSandboxPod(cleanCtx, sandboxID, podUID)
			_ = adapter.WaitPodGone(cleanCtx, sandboxID, podUID, 500*time.Millisecond)
		}
		_ = adapter.DeleteSandboxSecret(cleanCtx, sandboxID, secRes.UID)
	}()

	spec := SandboxPodSpec{
		SandboxID:               sandboxID,
		TemplateImage:           templateImg,
		DaemonImage:             daemonImg,
		UID:                     uid,
		GID:                     gid,
		DeadlineAt:              deadlineAt,
		IdleTimeoutSeconds:      300,
		CPURequest:              resource.MustParse("250m"),
		CPULimit:                resource.MustParse("1"),
		MemoryRequest:           resource.MustParse("256Mi"),
		MemoryLimit:             resource.MustParse("1Gi"),
		EphemeralStorageRequest: resource.MustParse("512Mi"),
		EphemeralStorageLimit:   resource.MustParse("2Gi"),
		WorkVolumeSizeLimit:     resource.MustParse("1Gi"),
		DaemonStateSizeLimit:    resource.MustParse("256Mi"),
	}
	podRes := adapter.CreateSandboxPod(ctx, spec)
	if podRes.Outcome != OutcomeSucceeded || podRes.UID == "" {
		t.Fatalf("CreateSandboxPod: %+v", podRes)
	}
	podUID = podRes.UID

	// Wait until Pod is Running with an assigned IP and mTLS /v1/ready succeeds.
	var ready daemonv1.ReadyResponse
	for {
		obs, err := adapter.GetSandboxPod(ctx, sandboxID)
		if err == nil && obs.Exists && obs.Owned && obs.UID == podUID && obs.Phase == corev1.PodRunning && obs.IP != "" {
			ready, err = adapter.VerifySandboxReady(ctx, sandboxID, podUID)
			if err == nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for sandbox ready: %v", ctx.Err())
		case <-time.After(time.Second):
		}
	}
	t.Logf("ready verified: sandboxId=%s podUid=%s daemonVersion=%s workspacePreexisting=%v", ready.SandboxID, ready.PodUID, ready.DaemonVersion, ready.WorkspacePreexisting)

	// Re-initialize a brand-new CP client/adapter to verify restart reconnect.
	client2, err := NewClient(apiURL, auth, caFile, cpNS)
	if err != nil {
		t.Fatalf("reinit NewClient: %v", err)
	}
	adapter2, err := client2.NewSandboxAdapter(execNS, SandboxLimiterConfig{})
	if err != nil {
		t.Fatalf("reinit NewSandboxAdapter: %v", err)
	}
	if err := adapter2.ConfigureSandboxTLS(ctx, refs); err != nil {
		t.Fatalf("reinit ConfigureSandboxTLS: %v", err)
	}
	st, err := adapter2.GetSandboxDaemonStatus(ctx, sandboxID, podUID)
	if err != nil || st.Lifecycle != daemonv1.LifecycleRunning {
		t.Fatalf("reconnected GetSandboxDaemonStatus: st=%+v err=%v", st, err)
	}

	// Explicit stop and UID-checked reclaim.
	if _, err := adapter2.StopSandboxDaemon(ctx, sandboxID, podUID, daemonv1.StopRequest{Reason: daemonv1.StopReasonDeletedByCaller}); err != nil {
		t.Fatalf("StopSandboxDaemon: %v", err)
	}
	if delPod := adapter2.DeleteSandboxPod(ctx, sandboxID, podUID); delPod.Outcome != OutcomeSucceeded {
		t.Fatalf("DeleteSandboxPod: %+v", delPod)
	}
	if err := adapter2.WaitPodGone(ctx, sandboxID, podUID, 500*time.Millisecond); err != nil {
		t.Fatalf("WaitPodGone: %v", err)
	}
	if delSec := adapter2.DeleteSandboxSecret(ctx, sandboxID, secRes.UID); delSec.Outcome != OutcomeSucceeded {
		t.Fatalf("DeleteSandboxSecret: %+v", delSec)
	}
}

func envDefault(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt64Default(k string, def int64) int64 {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return def
	}
	return n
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
