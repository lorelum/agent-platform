package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/execution"
	"github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/native/pi"
)

func TestExecutionCallValidation(t *testing.T) {
	f := newFixture(t)
	input := goodInput(t)
	for _, tc := range []struct {
		name   string
		change func(*Request)
		code   string
	}{
		{"missing timeout", func(r *Request) { r.TimeoutSeconds = 0 }, CodeInputInvalid},
		{"excess timeout", func(r *Request) { r.TimeoutSeconds = 3601 }, CodeInputInvalid},
		{"protocol membership", func(r *Request) { r.Protocol = "messages" }, CodeProtocolNotAllowed},
		{"model membership", func(r *Request) { r.Model = "other" }, CodeModelNotAllowed},
		{"absolute prompt", func(r *Request) { r.PromptFile = "/inputs/prompt.md" }, CodeInputPathInvalid},
		{"prompt traversal", func(r *Request) { r.PromptFile = "inputs/../workspace/a.txt" }, CodeInputPathInvalid},
		{"missing prompt", func(r *Request) { r.PromptFile = "inputs/missing" }, CodeInputPathInvalid},
		{"odd args", func(r *Request) { r.PiArgs = []string{"--skill"} }, CodeInputInvalid},
		{"prompt override", func(r *Request) { r.PiArgs = []string{"--prompt-file", "inputs/prompt.md"} }, CodeInputInvalid},
		{"arbitrary command", func(r *Request) { r.PiArgs = []string{"--command", "sh"} }, CodeInputInvalid},
		{"workspace skill", func(r *Request) { r.PiArgs = []string{"--skill", "workspace/a.txt"} }, CodeInputPathInvalid},
		{"escaped session", func(r *Request) { r.PiArgs = []string{"--session", "../session/a"} }, CodeInputPathInvalid},
		{"invalid session ID", func(r *Request) { r.PiArgs = []string{"--session", ".."} }, CodeInputPathInvalid},
		{"NUL scalar", func(r *Request) { r.PiArgs = []string{"--tools", "read\x00"} }, CodeInputInvalid},
		{"extension traversal", func(r *Request) { r.PiArgs = []string{"--extension", "inputs/../workspace/a.txt"} }, CodeInputPathInvalid},
		{"absolute system prompt", func(r *Request) { r.PiArgs = []string{"--append-system-prompt", "/inputs/prompt.md"} }, CodeInputPathInvalid},
		{"backslash skill", func(r *Request) { r.PiArgs = []string{"--skill", `inputs\skill.md`} }, CodeInputPathInvalid},
		{"path before bad flag", func(r *Request) { r.PiArgs = []string{"--skill", "workspace/a.txt", "--unknown", "x"} }, CodeInputPathInvalid},
		{"bad flag before path", func(r *Request) { r.PiArgs = []string{"--unknown", "x", "--skill", "workspace/a.txt"} }, CodeInputInvalid},
		{"path before NUL", func(r *Request) { r.PiArgs = []string{"--skill", "workspace/a.txt", "--tools", "x\x00"} }, CodeInputPathInvalid},
		{"odd args before path", func(r *Request) { r.PiArgs = []string{"--skill", "workspace/a.txt", "--tools"} }, CodeInputInvalid},
		{"missing extension", func(r *Request) { r.PiArgs = []string{"--extension", "inputs/missing"} }, CodeInputPathInvalid},
		{"missing session file", func(r *Request) { r.PiArgs = []string{"--session", "session/missing"} }, CodeInputPathInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := goodRequest()
			tc.change(&r)
			_, _, err := f.svc.Accept(t.Context(), "bench", tc.name, r, input)
			var rejected *RejectError
			if !errors.As(err, &rejected) || rejected.Code != tc.code {
				t.Fatalf("rejection: %v, want %s", err, tc.code)
			}
			if active, used, err := f.store.ExecutionAccounting(t.Context()); err != nil || active != 0 || used != 0 {
				t.Fatalf("invalid call changed accounting: %d %d %v", active, used, err)
			}
			if fileCount(t, f.dir, KindInput) != 0 {
				t.Fatal("invalid call wrote input")
			}
		})
	}
}

func TestCallSnapshotAndIdempotency(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	f.svc.cpImage = envImage
	deps := []environment.DependencyMapping{{From: "/deps", To: "app/deps"}}
	if err := f.store.SaveEnvironmentAdmission(ctx, environment.Environment{Name: "task", Image: envImage, Dependencies: deps}, environment.EnvironmentAdmission{Image: envImage, RuntimeImage: rtImage, Passed: true}); err != nil {
		t.Fatal(err)
	}
	r := goodRequest()
	r.PiArgs = []string{"--session", "session/state.jsonl", "--skill", "inputs/skill.md", "--thinking", "low"}
	input := tgz(t, map[string]string{"inputs/prompt.md": "do it", "inputs/skill.md": "skill", "session/state.jsonl": "session", "workspace/a": "x"})
	e, _, err := f.svc.Accept(ctx, "bench", "call", r, input)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e.Call, r.ExecutionCall) || !reflect.DeepEqual(e.Dependencies, deps) || e.CPImage != envImage {
		t.Fatalf("snapshot: %+v", e)
	}
	args := pi.WrapperArgs(e.Call.PromptFile, e.Call.PiArgs)
	if !reflect.DeepEqual(args, []string{"--prompt-file", "/inputs/prompt.md", "--session", "/session/state.jsonl", "--skill", "/inputs/skill.md", "--thinking", "low"}) {
		t.Fatalf("paths: %v", args)
	}
	deps[0].To = "changed"
	if err := f.store.SaveEnvironmentAdmission(ctx, environment.Environment{Name: "task", Image: envImage, Dependencies: deps}, environment.EnvironmentAdmission{Image: envImage, RuntimeImage: rtImage, Passed: true}); err != nil {
		t.Fatal(err)
	}
	f.svc.cpImage = rtImage
	replay, created, err := f.svc.Accept(ctx, "bench", "call", r, input)
	if err != nil || created || replay.Dependencies[0].To != "app/deps" || replay.CPImage != envImage {
		t.Fatalf("mutated snapshot: %+v %v", replay, err)
	}
	for _, change := range []func(*Request){func(r *Request) { r.TimeoutSeconds++ }, func(r *Request) { r.Protocol = "chat" }, func(r *Request) {
		r.PiArgs = []string{"--skill", "inputs/skill.md", "--session", "session/state.jsonl", "--thinking", "low"}
	}} {
		changed := r
		change(&changed)
		if _, _, err := f.svc.Accept(ctx, "bench", "call", changed, input); !errors.Is(err, execution.ErrIdempotencyConflict) {
			t.Fatalf("changed call replay: %v", err)
		}
	}
}

func TestPiScalarArgumentsPreserveNativeSemantics(t *testing.T) {
	f := newFixture(t)
	r := goodRequest()
	r.PiArgs = []string{"--thinking", "max", "--tools", "custom_*,read"}
	e, _, err := f.svc.Accept(t.Context(), "bench", "native", r, goodInput(t))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e.Call.PiArgs, r.PiArgs) {
		t.Fatal("native scalar values changed")
	}
	r.PiArgs = []string{"--tools", ""}
	if _, _, err := f.svc.Accept(t.Context(), "bench", "no-tools", r, goodInput(t)); err != nil {
		t.Fatalf("native empty tools selection rejected: %v", err)
	}
}

func TestCallInputLegacyRegularFile(t *testing.T) {
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	if err := tw.WriteHeader(&tar.Header{Name: "inputs/prompt.md", Mode: 0600, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	// Writer promotes TypeRegA itself; construct a legacy header on the wire.
	wire := raw.Bytes()
	wire[156] = tar.TypeRegA
	for i := 148; i < 156; i++ {
		wire[i] = ' '
	}
	checksum := 0
	for _, b := range wire[:512] {
		checksum += int(b)
	}
	copy(wire[148:156], fmt.Sprintf("%06o\x00 ", checksum))
	header, err := tar.NewReader(bytes.NewReader(wire)).Next()
	if err != nil || header.Typeflag != tar.TypeReg {
		t.Fatalf("legacy header normalization: %+v %v", header, err)
	}
	var packed bytes.Buffer
	gz := gzip.NewWriter(&packed)
	if _, err := gz.Write(wire); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := validateCallInput(execution.ExecutionCall{PromptFile: "inputs/prompt.md"}, packed.Bytes()); err != nil {
		t.Fatalf("legacy regular prompt rejected: %v", err)
	}
}

func TestCallInputReferencesRequireRegularFiles(t *testing.T) {
	for _, flag := range []string{"--append-system-prompt", "--skill", "--extension", "--session"} {
		t.Run(flag, func(t *testing.T) {
			ref := "inputs/directory"
			if flag == "--session" {
				ref = "session/directory"
			}
			var packed bytes.Buffer
			gz := gzip.NewWriter(&packed)
			tw := tar.NewWriter(gz)
			for _, h := range []*tar.Header{
				{Name: "inputs/prompt.md", Typeflag: tar.TypeReg, Mode: 0600},
				{Name: ref, Typeflag: tar.TypeDir, Mode: 0700},
			} {
				if err := tw.WriteHeader(h); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			err := validateCallInput(execution.ExecutionCall{PromptFile: "inputs/prompt.md", PiArgs: []string{flag, ref}}, packed.Bytes())
			var rejected *RejectError
			if !errors.As(err, &rejected) || rejected.Code != CodeInputPathInvalid {
				t.Fatalf("nonregular reference accepted: %v", err)
			}
		})
	}
}
