//go:build linux

package workerbridge

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTerminalRejectsStalePodBeforeActivation(t *testing.T) {
	broker := &terminalBroker{ctx: context.Background(), workerID: "ctr-current", uid: "pod-current"}
	for _, uid := range []string{"pod-old", "pod-current"} {
		req := httptest.NewRequest(http.MethodGet, "https://worker/v1/terminal", nil)
		req.Header.Set("X-AP-Worker-ID", "ctr-current")
		req.Header.Set("X-AP-Pod-UID", uid)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", terminalUpgrade)
		status := http.StatusNotFound
		if uid != broker.uid {
			req.Header.Set("X-AP-Terminal-Start", "1")
			status = http.StatusForbidden
		}
		reply := httptest.NewRecorder()
		broker.ServeHTTP(reply, req)
		if reply.Code != status || broker.process != nil {
			t.Fatalf("%s: status %d, activated %t", uid, reply.Code, broker.process != nil)
		}
	}
}
