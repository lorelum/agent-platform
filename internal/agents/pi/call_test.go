package pi

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
)

func TestNativeArguments(t *testing.T) {
	args := []string{"--append-system-prompt", "inputs/system", "--skill", "inputs/skill", "--extension", "inputs/extension", "--session", "session/state.jsonl", "--thinking", "max", "--tools", "custom_*,read", "--tools", ""}
	original := append([]string(nil), args...)
	refs, err := ValidateArgs(args)
	if err != nil {
		t.Fatal(err)
	}
	wantRefs := []FileReference{
		{"inputs/system", "inputs", "--append-system-prompt must reference an inputs file"},
		{"inputs/skill", "inputs", "--skill must reference an inputs file"},
		{"inputs/extension", "inputs", "--extension must reference an inputs file"},
		{"session/state.jsonl", "session", "session file must be within session"},
	}
	if !reflect.DeepEqual(refs, wantRefs) {
		t.Fatalf("references: %+v", refs)
	}
	want := []string{"--prompt-file", "/inputs/prompt", "--append-system-prompt", "/inputs/system", "--skill", "/inputs/skill", "--extension", "/inputs/extension", "--session", "/session/state.jsonl", "--thinking", "max", "--tools", "custom_*,read", "--tools", ""}
	got := WrapperArgs("inputs/prompt", args)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("invocation: %q", got)
	}
	got[3] = "changed"
	if !reflect.DeepEqual(args, original) {
		t.Fatal("mutated persisted/native arguments")
	}
	for _, id := range []string{"session-one", "A_123"} {
		refs, err := ValidateArgs([]string{"--session", id})
		if err != nil || len(refs) != 0 {
			t.Fatalf("session ID treated as file: %v %v", refs, err)
		}
		if got := WrapperArgs("inputs/prompt", []string{"--session", id}); got[3] != id {
			t.Fatalf("session ID changed: %v", got)
		}
	}
}

func TestInvalidNativeArguments(t *testing.T) {
	for _, tc := range []struct {
		args []string
		path bool
	}{
		{[]string{"--skill"}, false},
		{[]string{"--prompt-file", "inputs/other"}, false},
		{[]string{"--command", "sh"}, false},
		{[]string{"--tools", "read\x00"}, false},
		{[]string{"--session", ""}, true},
		{[]string{"--session", ".."}, true},
		{[]string{"--session", `session\escape`}, true},
	} {
		t.Run(fmt.Sprint(tc.args), func(t *testing.T) {
			_, err := ValidateArgs(tc.args)
			var invalid *ArgumentError
			if !errors.As(err, &invalid) || invalid.InvalidPath != tc.path {
				t.Fatalf("error classification: %v", err)
			}
		})
	}
}
