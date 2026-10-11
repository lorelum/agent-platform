package config

import "testing"

func TestLoadExecutionCredential(t *testing.T) {
	const token = "execution-token-0123456789abcdef-0123456789"
	cases := []struct {
		name, token, caller, admin string
		ok                         bool
	}{
		{"unset", "", "", "", true},
		{"valid", token, "benchmark", "admin", true},
		{"token only", token, "", "admin", false},
		{"caller only", "", "benchmark", "admin", false},
		{"same as management token", token, "benchmark", token, false},
		{"short token", "short", "benchmark", "admin", false},
		{"invalid caller", token, "Bench Mark", "admin", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CONTROL_PLANE_EXECUTION_TOKEN", tc.token)
			t.Setenv("CONTROL_PLANE_EXECUTION_CALLER_ID", tc.caller)
			t.Setenv("CONTROL_PLANE_TOKEN", tc.admin)
			c, err := Load()
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v want ok=%v", err, tc.ok)
			}
			if err == nil && (c.ExecutionToken != tc.token || c.ExecutionCallerID != tc.caller) {
				t.Fatalf("%+v", c)
			}
		})
	}
}
