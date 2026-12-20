package environment

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/residentagents"
)

func TestBridgeCandidateRequiresCentral(t *testing.T) {
	s := &Service{}
	if _, err := s.resolveBridge("worker", ResidentCombination{WorkerTerminalVersion: "1"}, StorageLayoutLegacy); err == nil {
		t.Fatal("accepted bridge-only candidate without Central")
	}
	if _, err := s.resolveBridge("worker", ResidentCombination{}, StorageLayoutV2); err == nil {
		t.Fatal("accepted v2 storage layout without Central")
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

func manifestWithThirdAgent(t *testing.T) residentagents.Manifest {
	t.Helper()
	entries := append(residentagents.Default().Agents(), residentagents.Agent{
		ID:          "agy",
		DisplayName: "AGY",
		ImageName:   "agy-assets",
		Delivery: residentagents.Delivery{
			Mode:         residentagents.DeliveryImageVolume,
			VolumeName:   "agy-program",
			MountPath:    "/opt/agents/agy",
			ImageSubPath: "opt/agent-assets/agy",
		},
		StateVolume: &residentagents.StateVolume{
			Role:           "agy-state",
			ClaimSuffix:    "-agy-state",
			MountPath:      "/var/lib/agy-state",
			DefaultStorage: "2Gi",
		},
		AssemblyCapabilities: residentagents.AssemblyCapabilities{Instructions: true, MCP: true, Plugins: false},
		AllowAdopt:           false,
	})
	m, err := residentagents.New(entries)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestResolveResidentAgentsWithManifest(t *testing.T) {
	m := manifestWithThirdAgent(t)
	cases := []struct {
		name        string
		requested   []string
		framework   string
		wantAgents  []string
		wantPrimary string
		wantErr     error
	}{
		{"default-omitted-stays-codex-omp", nil, "", []string{"codex", "omp"}, "codex", nil},
		{"codex-only", []string{"codex"}, "", []string{"codex"}, "codex", nil},
		{"omp-only", []string{"omp"}, "", []string{"omp"}, "omp", nil},
		{"reversed-omp-codex-keeps-codex-primary", []string{"omp", "codex"}, "", []string{"omp", "codex"}, "codex", nil},
		{"third-agent-only-derives-self", []string{"agy"}, "", []string{"agy"}, "agy", nil},
		{"third-agent-with-matching-framework", []string{"agy"}, "agy", []string{"agy"}, "agy", nil},
		{"third-agent-mismatched-framework", []string{"agy"}, "omp", nil, "", apperr.ErrInvalid},
		{"duplicate", []string{"agy", "agy"}, "", nil, "", apperr.ErrInvalid},
		{"unknown", []string{"unknown"}, "", nil, "", apperr.ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agents, primary, err := resolveResidentAgentsWith(m, tc.requested, tc.framework)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !slices.Equal(agents, tc.wantAgents) || primary != tc.wantPrimary {
				t.Fatalf("got (%v, %q), want (%v, %q)", agents, primary, tc.wantAgents, tc.wantPrimary)
			}
		})
	}
}

func TestCreationRefsWithManifest(t *testing.T) {
	m := manifestWithThirdAgent(t)
	refs, err := CreationRefsWith(m, "ctr-123", ResidentCombination{
		Base: ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v1.0"},
		Agents: map[string]ResidentImage{
			"omp": {Repository: "ghcr.io/example/omp-assets", Tag: "baseline-v1.0"},
			"agy": {Repository: "ghcr.io/example/agy-assets", Tag: "baseline-v1.0"},
		},
	}, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if refs.VolumeClaims["omp-state"] != "ctr-123-omp-state" || refs.VolumeClaims["agy-state"] != "ctr-123-agy-state" {
		t.Fatalf("unexpected volume claims: %+v", refs.VolumeClaims)
	}
	if _, hasCodex := refs.VolumeClaims["codex-home"]; hasCodex {
		t.Fatalf("unexpected codex-home claim: %+v", refs.VolumeClaims)
	}
	if refs.StorageLayoutVersion != StorageLayoutLegacy || refs.VolumeClaims["paseo-home"] != "ctr-123-paseo" {
		t.Fatalf("non-central creation refs changed legacy layout: %+v", refs)
	}
	v2Refs, err := CreationRefsWith(m, "ctr-456", ResidentCombination{
		Base: ResidentImage{Repository: "ghcr.io/example/resident-worker", Tag: "baseline-v1.0"},
		Agents: map[string]ResidentImage{
			"omp": {Repository: "ghcr.io/example/omp-assets", Tag: "baseline-v1.0"},
			"agy": {Repository: "ghcr.io/example/agy-assets", Tag: "baseline-v1.0"},
		},
	}, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if v2Refs.StorageLayoutVersion != StorageLayoutV2 {
		t.Fatalf("central creation layout = %q, want %q", v2Refs.StorageLayoutVersion, StorageLayoutV2)
	}
	if _, hasPaseo := v2Refs.VolumeClaims["paseo-home"]; hasPaseo {
		t.Fatalf("v2 creation must omit paseo-home: %+v", v2Refs.VolumeClaims)
	}
	if err := ValidateStorageLayoutVersion("99"); !errors.Is(err, ErrSpecDrift) {
		t.Fatalf("unknown storage layout version accepted: %v", err)
	}
	if err := v2Refs.ValidateStorageLayout(false); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("v2 storage layout without Central accepted: %v", err)
	}
}
