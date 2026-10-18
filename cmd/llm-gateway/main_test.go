package main

import (
	"strings"
	"testing"
)

func TestEnvPrefixes(t *testing.T) {
	t.Run("空值不开放 ClusterIP", func(t *testing.T) {
		t.Setenv(envClusterCIDRs, "")
		got, err := envPrefixes(envClusterCIDRs)
		if err != nil || got != nil {
			t.Fatalf("envPrefixes() = %v, %v", got, err)
		}
	})

	t.Run("IPv4 CIDR 规范化为掩码", func(t *testing.T) {
		t.Setenv(envClusterCIDRs, "10.43.1.2/16, 10.44.0.0/16")
		got, err := envPrefixes(envClusterCIDRs)
		if err != nil {
			t.Fatalf("envPrefixes: %v", err)
		}
		if len(got) != 2 || got[0].String() != "10.43.0.0/16" || got[1].String() != "10.44.0.0/16" {
			t.Fatalf("envPrefixes() = %v", got)
		}
	})

	for _, tc := range []struct {
		name, raw, wantErr string
	}{
		{"非法 CIDR", "not-a-cidr", "非法"},
		{"空项", "10.43.0.0/16,,10.44.0.0/16", "为空"},
		{"IPv6 CIDR", "2001:db8::/32", "IPv4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envClusterCIDRs, tc.raw)
			_, err := envPrefixes(envClusterCIDRs)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("envPrefixes() err = %v, want contains %q", err, tc.wantErr)
			}
		})
	}
}
