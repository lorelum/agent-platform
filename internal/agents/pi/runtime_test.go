package pi

import (
	"reflect"
	"testing"
)

func TestExecutionEnvironment(t *testing.T) {
	for _, tc := range []struct{ protocol, api, suffix string }{
		{"responses", "openai-responses", "/v1"}, {"chat", "openai-completions", "/v1"}, {"messages", "anthropic-messages", ""},
	} {
		t.Run(tc.api, func(t *testing.T) {
			if api := GatewayAPI(tc.protocol); api != tc.api {
				t.Fatalf("native API: %q", api)
			}
			vars := ExecutionEnvironment("http://gateway:8082", tc.api, "chosen-model", "[]")
			want := []Variable{{"AP_GATEWAY_BASE_URL", "http://gateway:8082" + tc.suffix}, {"AP_GATEWAY_API", tc.api}, {"AP_MODEL_ID", "chosen-model"}, {"AP_DEP_MAP", "[]"}, {"HOME", "/scratch/home"}, {"PI_CODING_AGENT_DIR", "/scratch/pi-agent"}, {"TMPDIR", "/scratch/tmp"}}
			if !reflect.DeepEqual(vars, want) {
				t.Fatalf("environment: %+v", vars)
			}
		})
	}
	if !reflect.DeepEqual(ExecutionDirectories(), []string{"/scratch/home", "/scratch/pi-agent", "/scratch/tmp"}) {
		t.Fatal("native scratch directories changed")
	}
}

func TestAdmissionRequirements(t *testing.T) {
	want := []Probe{
		{"node-probe", []string{"/rt/bin/node", "--version"}, "ENVIRONMENT_RUNTIME_INCOMPATIBLE"},
		{"pi-probe", []string{"/rt/bin/pi", "--version"}, "ENVIRONMENT_PI_UNAVAILABLE"},
		{"bash-probe", []string{"bash", "-c", "true"}, "ENVIRONMENT_BASH_UNAVAILABLE"},
	}
	got := append(RuntimeProbes(), EnvironmentProbe())
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("probes: %+v", got)
	}
	for _, probe := range want {
		if code := AdmissionFailureCode(probe.Name); code != probe.FailureCode {
			t.Fatalf("failure code for %s: %s", probe.Name, code)
		}
	}
	if AdmissionFailureCode("runtime") != "ENVIRONMENT_ADMISSION_FAILED" {
		t.Fatal("unknown probe classification changed")
	}
	env := AdmissionEnvironment()
	wantEnv := []Variable{{"HOME", "/scratch"}, {"PI_CODING_AGENT_DIR", "/scratch/pi-agent"}, {"TMPDIR", "/tmp"}, {"PI_OFFLINE", "1"}, {"PI_SKIP_VERSION_CHECK", "1"}, {"PI_TELEMETRY", "0"}}
	if !reflect.DeepEqual(env, wantEnv) {
		t.Fatalf("offline admission environment: %+v", env)
	}
	// Callers may build their own process specs without mutating future requirements.
	got[0].Command[0] = "changed"
	env[0].Value = "changed"
	if RuntimeProbes()[0].Command[0] != "/rt/bin/node" || AdmissionEnvironment()[0].Value != "/scratch" {
		t.Fatal("shared mutable requirements")
	}
}
