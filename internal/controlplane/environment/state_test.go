package environment

import (
	"context"
	"encoding/json"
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

type noopProjectionProvider struct{}

func (noopProjectionProvider) PrepareProjection(context.Context, Container, map[string]ResidentImage) (ConfigProjection, *OMPProjection, string, error) {
	return ConfigProjection{}, nil, "", nil
}

func TestServiceNamespaceNormalization(t *testing.T) {
	combination := ResidentCombination{
		Base:   ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v1.0"},
		Agents: map[string]ResidentImage{"codex": {Repository: "ghcr.io/example/codex-assets", Tag: "baseline-v1.0"}},
	}
	refsJSON, err := json.Marshal(K8sRefs{
		Deployment:     "ctr-ns",
		Service:        "ctr-ns",
		ConfigMap:      "ctr-ns-config",
		VolumeClaims:   map[string]string{"workspace": "ws"},
		IdentitySecret: "ctr-ns-paseo-identity",
		Combination:    &combination,
		Complete:       true,
	})
	if err != nil {
		t.Fatal(err)
	}
	container := Container{
		ID:          "ctr-ns",
		Name:        "ns-worker",
		Framework:   "codex",
		Status:      "running",
		K8sRefsJSON: string(refsJSON),
	}

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "empty defaults to agents", input: "", want: "agents"},
		{name: "whitespace defaults to agents", input: " \t\n ", want: "agents"},
		{name: "explicit namespace propagates", input: "custom-ns", want: "custom-ns"},
		{name: "explicit namespace trims whitespace", input: "  custom-ns  ", want: "custom-ns"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewService(nil, nil, nil, nil, tc.input, nil)
			svc.projection = noopProjectionProvider{}
			if got := svc.namespace(); got != tc.want {
				t.Fatalf("namespace() = %q, want %q", got, tc.want)
			}
			spec, err := svc.workerSpec(context.Background(), container)
			if err != nil {
				t.Fatalf("workerSpec: %v", err)
			}
			if spec.Namespace != tc.want {
				t.Fatalf("WorkerSpec.Namespace = %q, want %q", spec.Namespace, tc.want)
			}
			if spec.ExistingRefs == nil {
				t.Fatal("WorkerSpec.ExistingRefs = nil, want non-nil")
			}
			if spec.ExistingRefs.Namespace != tc.want {
				t.Fatalf("ExistingRefs.Namespace = %q, want %q", spec.ExistingRefs.Namespace, tc.want)
			}
		})
	}
}
