package v1

import (
	"errors"
	"testing"
)

func TestRunCommandDoesNotFallThroughOnInvalidMCPArguments(t *testing.T) {
	const source = "mcp-aaaaaaaaaaaaaaaaaaaaaaaa"
	const command = "/mcp:" + source + ":lookup"
	for _, input := range []string{command + " []", command + " {\"q\":1} null", "/mcp", "/mcp:" + source} {
		if _, err := ParseRunCommand(input); !errors.Is(err, ErrInvalidRunCommand) {
			t.Errorf("%q treated as ordinary text or valid MCP command: %v", input, err)
		}
	}
	for input, args := range map[string]string{command: "{}", command + "\u00a0{\n\"q\":1}": "{\n\"q\":1}"} {
		got, err := ParseRunCommand(input)
		if err != nil || got.Kind != "mcp" || got.SourceID != source || got.Name != "lookup" || string(got.Arguments) != args {
			t.Errorf("%q parsed as %+v, %v", input, got, err)
		}
	}
	if got, err := ParseRunCommand("Check /mcp:syntax in the docs"); err != nil || got.Kind != "" {
		t.Errorf("ordinary prompt parsed as %+v, %v", got, err)
	}
}

func TestParseRunCommandSkillAllowsDotUnderscoreAndLeadingDigit(t *testing.T) {
	for _, name := range []string{"01-audit", "code_review", "api.v2", "release-notes"} {
		got, err := ParseRunCommand("/skill:" + name + " check this")
		if err != nil || got.Kind != "skill" || got.Name != name || got.Text != "check this" {
			t.Fatalf("/skill:%s parsed as %+v, err=%v", name, got, err)
		}
	}
	for _, bad := range []string{"/skill:.", "/skill:..", "/skill:.hidden", "/skill:_lead", "/skill:-lead", "/skill:Upper"} {
		if _, err := ParseRunCommand(bad); !errors.Is(err, ErrInvalidRunCommand) {
			t.Fatalf("%q should be invalid, got err=%v", bad, err)
		}
	}
}
