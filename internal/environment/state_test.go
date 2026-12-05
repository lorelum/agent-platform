package environment

import (
	"testing"
	"time"
)

func TestBridgeCandidateRequiresCentral(t *testing.T) {
	s := &Service{}
	if _, err := s.resolveBridge("worker", ResidentCombination{WorkerTerminalVersion: "1"}); err == nil {
		t.Fatal("accepted bridge-only candidate without Central")
	}
}

func TestTransitionWhitelist(t *testing.T) {
	legal := [][2]string{
		{"creating", "running"}, {"creating", "failed"},
		{"running", "released"}, {"running", "failed"},
		{"failed", "creating"}, {"failed", "released"},
		{"released", "creating"}, {"released", "deleting"},
		{"running", "running"}, {"creating", "creating"},
	}
	for _, tr := range legal {
		if !transitionAllowed(tr[0], tr[1]) {
			t.Errorf("合法迁移被拒：%s → %s", tr[0], tr[1])
		}
	}
	illegal := [][2]string{
		{"creating", "released"}, {"creating", "deleting"},
		{"running", "creating"}, {"running", "deleting"},
		{"failed", "running"}, {"failed", "deleting"},
		{"released", "running"}, {"released", "failed"},
		{"deleting", "running"}, {"deleting", "released"},
		{"unknown-future", "running"},
	}
	for _, tr := range illegal {
		if transitionAllowed(tr[0], tr[1]) {
			t.Errorf("非法迁移被放行：%s → %s", tr[0], tr[1])
		}
	}
}
func TestRetryableFailureReasons(t *testing.T) {
	for _, reason := range []string{FailureReasonImagePullBackoff, FailureReasonQuotaExceeded, FailureReasonPVCConflict, FailureReasonProvisionFailed} {
		if !retryableFailureReason(reason) {
			t.Errorf("%s should be retryable", reason)
		}
	}
	if !retryableFailureReason(FailureReasonRuntimeUnavailable) {
		t.Error("runtime_unavailable should be retryable (light path, #88)")
	}
	// #117 唤醒自愈：WaitReady 超时必须可重试——否则唤醒链的「失败由
	// 重试循环收敛」承诺对 ready_timeout 落空（live #119 后续发现）。
	if !retryableFailureReason(FailureReasonReadyTimeout) {
		t.Error("ready_timeout should be retryable (wake self-heal, #117)")
	}
	for _, reason := range []string{"", FailureReasonSpecDrift, FailureReasonObjectMissing, "unknown-future"} {
		if retryableFailureReason(reason) {
			t.Errorf("%q must not be retried", reason)
		}
	}
	if retryEligible(time.Now().UTC().Format("2006-01-02 15:04:05"), time.Now().UTC()) {
		t.Error("fresh failure should not be immediately retryable")
	}
}
