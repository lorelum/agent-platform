package github

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

func TestAdvertisedHEAD(t *testing.T) {
	branch, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	packet := func(line string) string { return fmt.Sprintf("%04x%s", len(line)+4, line) }
	for _, tc := range []struct{ name, wire, want string }{
		{"exact HEAD after branch", packet("# service=git-upload-pack\n") + "0000" + packet("version 1\n") + packet(branch+" refs/heads/main\n") + packet(head+" HEAD\x00multi_ack\n") + "0000", head},
		{"branch cannot substitute HEAD", packet(branch+" refs/heads/main\n") + "0000", ""},
		{"truncated HEAD packet", "0068" + head + " HEAD\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := advertisedHEAD([]byte(tc.wire))
			if tc.want == "" {
				if !errors.Is(err, apperr.ErrInvalid) {
					t.Fatalf("malformed advertisement accepted: %q %v", got, err)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("wrong advertised HEAD: %q %v", got, err)
			}
		})
	}
}
