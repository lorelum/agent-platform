package sandboxdaemon

import (
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

func TestDownloadRejectsFIFOAndDoesNotRenewIdle(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const uid = "22222222-2222-4222-8222-222222222222"
	pki := newTestPKI(t)
	now := time.Now().UTC().Truncate(time.Second)
	var elapsed atomic.Int64
	_, sm, layout, addr := startTestServer(t, pki, id, uid, func() time.Time { return now.Add(time.Duration(elapsed.Load())) })
	before := sm.Status()
	elapsed.Store(int64(10 * time.Second))
	client := newTestClient(t, pki, id, pki.cpClientCert)
	headers := map[string]string{daemonv1.HeaderProtocol: daemonv1.ProtocolVersion, daemonv1.HeaderSandboxID: id, daemonv1.HeaderPodUID: uid}
	if err := syscall.Mkfifo(filepath.Join(layout.Outputs, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layout.Outputs, "ok"), []byte("answer"), 0600); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"fifo": 422, "ok": 200} {
		resp, _ := doReq(t, client, http.MethodGet, addr, daemonv1.PathFiles+"?path=outputs/"+path, headers, "")
		if resp.StatusCode != want {
			t.Fatalf("%s: %s", path, resp.Status)
		}
		sm.WaitActiveDone(t.Context())
	}
	if after := sm.Status(); after.IdleSince != before.IdleSince || after.DeadlineAt != before.DeadlineAt || after.ActiveOp != nil {
		t.Fatalf("file read changed activity: %+v", after)
	}
}
