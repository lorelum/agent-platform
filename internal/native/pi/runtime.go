package pi

// Variable is a literal native process environment value, not a Secret reference.
type Variable struct{ Name, Value string }

func ExecutionDirectories() []string {
	return []string{"/scratch/home", "/scratch/pi-agent", "/scratch/tmp"}
}

// GatewayAPI maps the accepted platform protocol to Pi's native model API name.
func GatewayAPI(protocol string) string {
	return map[string]string{"responses": "openai-responses", "chat": "openai-completions", "messages": "anthropic-messages"}[protocol]
}

func ExecutionEnvironment(gatewayBase, api, model, dependencies string) []Variable {
	// OpenAI SDK paths are relative to /v1; Anthropic appends /v1/messages itself.
	if api == "openai-responses" || api == "openai-completions" {
		gatewayBase += "/v1"
	}
	return []Variable{
		{"AP_GATEWAY_BASE_URL", gatewayBase}, {"AP_GATEWAY_API", api},
		{"AP_MODEL_ID", model}, {"AP_DEP_MAP", dependencies},
		{"HOME", "/scratch/home"}, {"PI_CODING_AGENT_DIR", "/scratch/pi-agent"}, {"TMPDIR", "/scratch/tmp"},
	}
}

// Probe is a native process check; Kubernetes owns its image, isolation, resources,
// mounts, execution and observation. FailureCode preserves the admission contract.
type Probe struct {
	Name        string
	Command     []string
	FailureCode string
}

func AdmissionEnvironment() []Variable {
	return []Variable{
		{"HOME", "/scratch"}, {"PI_CODING_AGENT_DIR", "/scratch/pi-agent"}, {"TMPDIR", "/tmp"},
		{"PI_OFFLINE", "1"}, {"PI_SKIP_VERSION_CHECK", "1"}, {"PI_TELEMETRY", "0"},
	}
}

func RuntimeProbes() []Probe {
	return []Probe{
		{"node-probe", []string{"/rt/bin/node", "--version"}, "ENVIRONMENT_RUNTIME_INCOMPATIBLE"},
		{"pi-probe", []string{"/rt/bin/pi", "--version"}, "ENVIRONMENT_PI_UNAVAILABLE"},
	}
}

func EnvironmentProbe() Probe {
	return Probe{"bash-probe", []string{"bash", "-c", "true"}, "ENVIRONMENT_BASH_UNAVAILABLE"}
}

func AdmissionFailureCode(probeName string) string {
	for _, probe := range append(RuntimeProbes(), EnvironmentProbe()) {
		if probe.Name == probeName {
			return probe.FailureCode
		}
	}
	return "ENVIRONMENT_ADMISSION_FAILED"
}
