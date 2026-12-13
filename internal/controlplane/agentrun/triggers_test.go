package agentrun

import (
	"testing"
	"time"
)

func TestAgentScheduleDSTUsesDistinctUTCInstants(t *testing.T) {
	for _, tc := range []struct {
		cron, start string
		next        []string
	}{
		{"30 2 * * *", "2026-03-08T00:00:00Z", []string{"2026-03-09T06:30:00Z"}},
		{"30 1 * * *", "2026-11-01T00:00:00Z", []string{"2026-11-01T05:30:00Z", "2026-11-01T06:30:00Z", "2026-11-02T06:30:00Z"}},
	} {
		plan, err := (Schedule{Cron: tc.cron, Timezone: "America/New_York"}).Parse()
		if err != nil {
			t.Fatal(err)
		}
		at, err := time.Parse(time.RFC3339, tc.start)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range tc.next {
			at = plan.Next(at).UTC()
			if at.Format(time.RFC3339) != want {
				t.Fatalf("%s after %s: got %s, want %s", tc.cron, tc.start, at, want)
			}
		}
	}
}
