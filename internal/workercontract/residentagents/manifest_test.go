package residentagents

import (
	"slices"
	"testing"
)

func TestDefaultManifest(t *testing.T) {
	m := Default()
	if got := m.IDs(); !slices.Equal(got, []string{"codex", "omp"}) {
		t.Fatalf("IDs() = %v, want [codex omp]", got)
	}
	codex, ok := m.Lookup("codex")
	if !ok || codex.Delivery.Mode != DeliveryImageVolume || !codex.AllowAdopt || codex.StateVolume == nil || codex.StateVolume.Role != "codex-home" {
		t.Fatalf("unexpected codex entry: %+v, ok=%v", codex, ok)
	}
	omp, ok := m.Lookup("omp")
	if !ok || omp.Delivery.Mode != DeliveryImageVolume || omp.AllowAdopt || omp.StateVolume == nil || omp.StateVolume.Role != "omp-state" {
		t.Fatalf("unexpected omp entry: %+v, ok=%v", omp, ok)
	}
	if primary, ok := m.Primary(map[string]struct{}{"omp": {}, "codex": {}}); !ok || primary != "codex" {
		t.Fatalf("Primary({omp,codex}) = %q, %v; want codex", primary, ok)
	}
}

func TestManifestRejectsInvalidEntries(t *testing.T) {
	validCodex, _ := Default().Lookup("codex")
	validOMP, _ := Default().Lookup("omp")

	third := func() Agent {
		return Agent{
			ID:          "agy",
			DisplayName: "AGY",
			ImageName:   "agy-assets",
			Delivery: Delivery{
				Mode:         DeliveryImageVolume,
				VolumeName:   "agy-program",
				MountPath:    "/opt/agents/agy",
				ImageSubPath: "opt/agent-assets/agy",
			},
			StateVolume: &StateVolume{
				Role:           "agy-state",
				ClaimSuffix:    "-agy-state",
				MountPath:      "/var/lib/agy-state",
				DefaultStorage: "2Gi",
			},
			AssemblyCapabilities: AssemblyCapabilities{Instructions: true, MCP: true, Plugins: false},
			AllowAdopt:           false,
		}
	}

	cases := []struct {
		name   string
		agents []Agent
	}{
		{"empty", nil},
		{"duplicate-id", []Agent{validCodex, validCodex}},
		{"duplicate-state-role", func() []Agent {
			a := third()
			a.StateVolume.Role = validOMP.StateVolume.Role
			return []Agent{validOMP, a}
		}()},
		{"duplicate-claim-suffix", func() []Agent {
			a := third()
			a.StateVolume.ClaimSuffix = validOMP.StateVolume.ClaimSuffix
			return []Agent{validOMP, a}
		}()},
		{"common-claim-suffix-conflict", func() []Agent {
			a := third()
			a.StateVolume.ClaimSuffix = "-workspace"
			return []Agent{a}
		}()},
		{"program-and-state-volume-conflict", func() []Agent {
			a := third()
			a.StateVolume.Role = a.Delivery.VolumeName
			return []Agent{a}
		}()},
		{"common-role-conflict", func() []Agent {
			a := third()
			a.StateVolume.Role = "workspace"
			return []Agent{a}
		}()},
		{"bad-mount-path", func() []Agent {
			a := third()
			a.Delivery.MountPath = "/opt/other/agy"
			return []Agent{a}
		}()},
		{"absolute-image-subpath", func() []Agent {
			a := third()
			a.Delivery.ImageSubPath = "/opt/agent-assets/agy"
			return []Agent{a}
		}()},
		{"traversal-image-subpath", func() []Agent {
			a := third()
			a.Delivery.ImageSubPath = "opt/../agy"
			return []Agent{a}
		}()},
		{"missing-image-subpath", func() []Agent {
			a := third()
			a.Delivery.ImageSubPath = ""
			return []Agent{a}
		}()},
		{"init-copy-missing-container-name", func() []Agent {
			a := validCodex
			a.Delivery.Mode = DeliveryInitCopy
			a.Delivery.ImageSubPath = ""
			a.Delivery.InitContainerName = ""
			return []Agent{a}
		}()},
		{"duplicate-state-mount-path", func() []Agent {
			a := third()
			a.StateVolume.MountPath = validOMP.StateVolume.MountPath
			return []Agent{validOMP, a}
		}()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.agents); err == nil {
				t.Fatalf("New(%s) unexpectedly succeeded", tc.name)
			}
		})
	}
}

func TestParseRejectsTrailingContent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		suffix string
	}{
		{"trailing-garbage", " garbage"},
		{"trailing-array", " []"},
		{"trailing-object", ` {"unexpected":1}`},
		{"trailing-incomplete", " {"},
		{"trailing-empty-object", " {}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := append([]byte(nil), embeddedManifest...)
			raw = append(raw, tc.suffix...)
			if _, err := Parse(raw); err == nil {
				t.Fatalf("Parse(%s) unexpectedly accepted trailing content", tc.name)
			}
		})
	}
}
