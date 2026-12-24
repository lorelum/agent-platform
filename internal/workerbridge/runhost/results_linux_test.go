//go:build linux

package runhost

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

func TestResultIndexRecoversPublicationAfterPodReplacement(t *testing.T) {
	cid, rid := "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002"
	h := &Host{ctx: t.Context(), uid: "original", root: filepath.Join(t.TempDir(), "agent-runs")}
	rec := record{Observation: wire.Observation{RunID: rid, PodUID: h.uid}, ConversationID: cid, VolumeUID: "bound"}
	dir := filepath.Join(h.root, rid)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := save(dir, rec); err != nil {
		t.Fatal(err)
	}
	result, err := h.prepareResult(cid, rid)
	if err != nil {
		t.Fatal(err)
	}
	contents := []byte("# Original\n")
	sum := sha256.Sum256(contents)
	manifest := wire.ArtifactManifest{CallID: "allowed", Artifact: wire.Artifact{ID: stableArtifactID(cid, rid, "allowed"),
		Name: "Result.md", Size: int64(len(contents)), SHA256: hex.EncodeToString(sum[:])}}
	call := toolCall{ArtifactManifest: manifest, Decision: "allow", Reason: "preauthorized"}
	if err := h.saveCall(&activeRun{record: rec}, &call); err != nil {
		t.Fatal(err)
	}
	published := filepath.Join(result, manifest.ID)
	if err := os.Mkdir(published, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(result, ".pending-killed"), 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(manifest)
	if err := os.WriteFile(filepath.Join(published, "complete.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(published, "report.md"), contents, 0600); err != nil {
		t.Fatal(err)
	}
	// The new Host receives no completion frame and may not adopt the old Run.
	replacement := &Host{uid: "replacement", root: h.root}
	route := wire.Path + rid + "/artifacts"
	get := func(host *Host, path string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path+"?conversationId="+cid+"&volumeUid=bound", nil)
		r.Header.Set(wire.PodHeader, host.uid)
		w := httptest.NewRecorder()
		host.ServeHTTP(w, r)
		return w
	}
	index := get(replacement, route)
	var artifacts []wire.Artifact
	if index.Code != http.StatusOK || json.Unmarshal(index.Body.Bytes(), &artifacts) != nil || len(artifacts) != 1 || artifacts[0] != manifest.Artifact {
		t.Fatalf("recovered index: %d %s", index.Code, index.Body)
	}
	if w := get(replacement, route+"/"+manifest.ID); w.Code != http.StatusOK || w.Body.String() != string(contents) {
		t.Fatalf("recovered body: %d %s", w.Code, w.Body)
	}
	empty := &Host{uid: "empty", root: filepath.Join(t.TempDir(), "agent-runs")}
	if w := get(empty, route); w.Code != http.StatusGone {
		t.Fatalf("empty volume recovery: %d %s", w.Code, w.Body)
	}
	for i := range maxResultEntries {
		if err := os.Mkdir(filepath.Join(result, fmt.Sprintf(".pending-%d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if w := get(replacement, route); w.Code != http.StatusGone {
		t.Fatalf("oversized result directory returned a partial index: %d", w.Code)
	}
	body := filepath.Join(published, "report.md")
	if err := os.Rename(body, body+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(body+".original", body); err != nil {
		t.Fatal(err)
	}
	if w := get(replacement, route+"/"+manifest.ID); w.Code != http.StatusGone {
		t.Fatalf("symbolic-link result download: %d", w.Code)
	}
}

func TestFullResultBudgetPreservesPriorDecisions(t *testing.T) {
	h := &Host{ctx: t.Context(), root: t.TempDir()}
	run := &activeRun{policy: "allow", reserved: wire.MaxArtifacts, calls: make(map[string]*toolCall), decisions: make(chan wire.Control, 1)}
	run.RunID, run.ConversationID = "run", "conversation"
	if err := os.Mkdir(filepath.Join(h.root, run.RunID), 0700); err != nil {
		t.Fatal(err)
	}
	a := wire.ArtifactManifest{Artifact: wire.Artifact{Name: "result.md", SHA256: strings.Repeat("a", 64)}}
	for i := range maxRunnerRequests + 1 {
		a.CallID = fmt.Sprintf("call-%d", i)
		a.ID = stableArtifactID(run.ConversationID, run.RunID, a.CallID)
		err := h.resultRequest(run, &a)
		if i == maxRunnerRequests {
			if _, statErr := os.Stat(h.callPath(run.RunID, a.ID)); err == nil || !os.IsNotExist(statErr) || len(run.calls) != maxRunnerRequests {
				t.Fatalf("over-budget result: err=%v stat=%v calls=%d", err, statErr, len(run.calls))
			}
			break
		}
		if err != nil || (<-run.decisions).Reason != "attachment_limit" {
			t.Fatalf("full result request %d: %v", i, err)
		}
	}
	a.CallID = "call-0"
	a.ID = stableArtifactID(run.ConversationID, run.RunID, a.CallID)
	if err := h.resultRequest(run, &a); err != nil || (<-run.decisions).Reason != "attachment_limit" {
		t.Fatalf("prior decision unavailable: %v", err)
	}
	a.Name = "changed.md"
	if err := h.resultRequest(run, &a); err != nil || (<-run.decisions).Reason != "call_conflict" {
		t.Fatalf("conflicting replay accepted: %v", err)
	}
}

func TestResultApprovalAfterDeadlineAuthorizesZeroPublications(t *testing.T) {
	cid, rid := "00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002"
	h := &Host{ctx: t.Context(), root: t.TempDir()}
	if err := os.Mkdir(filepath.Join(h.root, rid), 0700); err != nil {
		t.Fatal(err)
	}
	call := &toolCall{ArtifactManifest: wire.ArtifactManifest{CallID: "expired", Artifact: wire.Artifact{ID: stableArtifactID(cid, rid, "expired")}}, ExpiresAt: time.Unix(1, 0)}
	run := &activeRun{record: record{Observation: wire.Observation{RunID: rid}, ConversationID: cid},
		calls: map[string]*toolCall{call.CallID: call}, decisions: make(chan wire.Control, 1), reserved: 1}
	h.active = map[string]*activeRun{rid: run}
	req := wire.Control{Action: "permission", CallID: call.CallID, Decision: "allow", ConversationID: cid}
	if _, status := h.control(rid, req, 0, ""); status != http.StatusConflict {
		t.Fatalf("late approval: %d", status)
	}
	select {
	case decision := <-run.decisions:
		if decision.Decision != "deny" || decision.Reason != "expired" {
			t.Fatalf("runner received late authorization: %+v", decision)
		}
	default:
		t.Fatal("runner did not receive the expiry decision")
	}
	if _, status := h.control(rid, req, 0, ""); status != http.StatusConflict || run.EventCursor != 1 {
		t.Fatalf("late retry reapplied decision: %d, cursor %d", status, run.EventCursor)
	}
}

func TestPendingControlHTTPReceipt(t *testing.T) {
	for _, mode := range []string{"late", "timeout", "disconnect"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			const rid = "00000000-0000-0000-0000-000000000002"
			const cid = "00000000-0000-0000-0000-000000000001"
			run := &activeRun{commands: make(chan wire.Control, 1), promptAttempted: true}
			run.RunID, run.ConversationID = rid, cid
			h := &Host{root: t.TempDir(), uid: "pod", active: map[string]*activeRun{rid: run}}
			dir := filepath.Join(h.root, rid)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Error(err)
				}
				h.ServeHTTP(w, r)
			}))
			server.Config.WriteTimeout = 5 * time.Second
			server.Start()
			defer server.Close()
			post := func(ctx context.Context, input string) (int, error) {
				data, _ := json.Marshal(wire.Control{ConversationID: cid, Action: "steer", MessageID: "message", Input: input})
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+wire.Path+rid+"/control", bytes.NewReader(data))
				if err != nil {
					return 0, err
				}
				req.Header.Set(wire.PodHeader, h.uid)
				resp, err := server.Client().Do(req)
				if err != nil {
					return 0, err
				}
				resp.Body.Close()
				return resp.StatusCode, nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			done := make(chan struct{})
			var status int
			var err error
			go func() {
				status, err = post(ctx, "continue")
				close(done)
			}()
			select {
			case <-run.commands:
			case <-done:
				t.Fatalf("control not delivered: %d %v", status, err)
			}
			ack := func() { h.acknowledge(dir, run, wire.Frame{Type: "control_accepted", MessageID: "message"}) }
			switch mode {
			case "late":
				time.Sleep(5200 * time.Millisecond)
				ack()
			case "disconnect":
				cancel()
			}
			<-done
			switch mode {
			case "disconnect":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("disconnect: %d %v", status, err)
				}
			case "timeout":
				if err != nil || status != http.StatusConflict {
					t.Fatalf("unconfirmed control: %d %v", status, err)
				}
			case "late":
				if err != nil || status != http.StatusNoContent {
					t.Fatalf("late receipt: %d %v", status, err)
				}
				return
			}
			ack()
			if status, err := post(t.Context(), "continue"); status != http.StatusNoContent || err != nil {
				t.Fatalf("replay: %d %v", status, err)
			}
			if mode == "timeout" {
				return
			}
			if status, err := post(t.Context(), "different"); status != http.StatusConflict || err != nil || len(run.commands) != 0 {
				t.Fatalf("conflict or redelivery: %d %v", status, err)
			}
		})
	}
}

func TestDispatchCancelFencesLateStartButNotPartialClaim(t *testing.T) {
	const cid = "00000000-0000-0000-0000-000000000001"
	const rid = "00000000-0000-0000-0000-000000000002"
	req := wire.Control{Action: "cancel", MessageID: "stop", ConversationID: cid}
	m := wire.Manifest{RunID: rid, ConversationID: cid, Revision: 1, ContentID: "bound"}

	for _, claimed := range []bool{false, true} {
		h := &Host{ctx: t.Context(), uid: "original", root: t.TempDir()}
		if claimed {
			if err := os.Mkdir(filepath.Join(h.root, rid), 0700); err != nil {
				t.Fatal(err)
			}
			if _, status := h.control(rid, req, m.Revision, m.ContentID); status != http.StatusConflict {
				t.Fatalf("partial claim control = %d", status)
			}
			if _, status := h.observe(rid, 0); status != http.StatusConflict {
				t.Fatalf("partial claim observation = %d", status)
			}
			continue
		}
		if _, status := h.observe(rid, 0); status != http.StatusNotFound {
			t.Fatalf("unclaimed observation = %d", status)
		}
		if _, status := h.control(rid, req, m.Revision, m.ContentID); status != http.StatusNoContent {
			t.Fatalf("unclaimed control = %d", status)
		}
		reopened := &Host{ctx: t.Context(), uid: h.uid, root: h.root}
		if _, status := reopened.start(m); status != http.StatusConflict {
			t.Fatalf("late Start after reopening Worker = %d", status)
		}
		rec, status := reopened.observe(rid, 0)
		if status != http.StatusOK || rec.Status != wire.Cancelled || rec.Failure != wire.CancelledBeforePrompt ||
			rec.RunID != rid || rec.PodUID != h.uid || rec.Revision != m.Revision || rec.ContentID != m.ContentID {
			t.Fatalf("fenced observation = %+v, %d", rec, status)
		}
		if _, status := reopened.control(rid, req, 0, ""); status != http.StatusNoContent {
			t.Fatalf("receipt replay = %d", status)
		}
	}
}

func TestOldOMPAssetRejectsSkillsBeforeClaim(t *testing.T) {
	const rid = "00000000-0000-0000-0000-000000000002"
	h := &Host{ctx: t.Context(), uid: "current", root: t.TempDir(), draining: true}
	do := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, wire.Path+rid, strings.NewReader(body))
		req.Header.Set(wire.PodHeader, h.uid)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	if head := do(http.MethodHead, ""); head.Code != http.StatusNoContent ||
		head.Header().Get("X-AP-Agent-Conversations") != "1" ||
		head.Header().Get(wire.ResultCapability) != "" ||
		head.Header().Get(wire.RunCommandsV2Capability) != "" ||
		head.Header().Get(wire.ThinkingLevelCapability) != "" ||
		head.Header().Get(wire.CustomRuntimeCapability) != "" ||
		head.Header().Get(wire.PolicyOverridesCapability) != "" {
		t.Fatalf("old asset advertised unexpected capabilities: %d %v", head.Code, head.Header())
	}
	const base = `{"conversationId":"00000000-0000-0000-0000-000000000001","runId":"` + rid +
		`","definitionId":"demo","revision":1,"contentId":"bound","model":"offline/demo","systemInstructions":"test","input":"hello","tools":[]`
	if post := do(http.MethodPost, base+`,"skills":{"brief":"Be brief"}}`); post.Code != http.StatusUnprocessableEntity {
		t.Fatalf("old asset accepted a skill-bearing manifest: %d", post.Code)
	}
	reserved := strings.Replace(base, `"input":"hello"`, `"input":"/compact"`, 1) + `}`
	if post := do(http.MethodPost, reserved); post.Code != http.StatusUnprocessableEntity {
		t.Fatalf("old asset accepted a reserved explicit command: %d", post.Code)
	}
	if get := do(http.MethodGet, ""); get.Code != http.StatusNotFound {
		t.Fatalf("rejected Start left a claim: %d", get.Code)
	}
	b := customruntime.Inventory()
	h.customBundle = &b
	if head := do(http.MethodHead, ""); head.Header().Get(wire.ResultCapability) != "1" ||
		head.Header().Get(wire.RunCommandsV2Capability) != "1" ||
		head.Header().Get(wire.ThinkingLevelCapability) != "1" ||
		head.Header().Get(wire.CustomRuntimeCapability) != customruntime.Version ||
		head.Header().Get(wire.PolicyOverridesCapability) != "1" {
		t.Fatalf("managed v2 Worker did not advertise unified bundle capabilities: %v", head.Header())
	}
	if post := do(http.MethodPost, reserved); post.Code != http.StatusTooManyRequests {
		t.Fatalf("v2 asset did not reach admission for a reserved explicit command: %d", post.Code)
	}
}

func TestRunnerEventStatusIsDurableWithoutPromptReplay(t *testing.T) {
	const invalid = "runner_result_invalid_after_prompt"
	const tool = `{"type":"event","event":{"type":"tool","toolName":"read","id":"tool-1"`
	for _, tc := range []struct {
		name, frame, failure string
		selected             bool
		blockWrite           bool
		wantEvents           []string
	}{
		{name: "unauthorized tool", frame: `{"type":"event","event":{"type":"tool","toolName":"read","id":"tool-1","status":"running"}}`, failure: invalid},
		{name: "missing tool status", frame: tool + `}}`, selected: true, failure: invalid},
		{name: "unknown tool status", frame: tool + `,"status":"pending"}}`, selected: true, failure: invalid},
		{name: "valid tool statuses", frame: tool + `,"status":"running"}}` + "\n" +
			tool + `,"status":"completed"}}` + "\n" + tool + `,"status":"failed"}}`,
			selected: true, wantEvents: []string{"running", "completed", "failed"}},
		{name: "missing event", frame: `{"type":"event"}`, failure: invalid},
		{name: "missing text", frame: `{"type":"event","event":{"type":"assistant","id":"a-1"}}`, failure: invalid},
		{name: "malformed NDJSON", frame: `{"type":"event"`, failure: invalid},
		{name: "write failure", frame: `{"type":"event","event":{"type":"assistant","id":"a-1","text":"hello"}}`, failure: "event_write_failed", blockWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cid = "00000000-0000-0000-0000-000000000001"
			const rid = "00000000-0000-0000-0000-000000000002"
			root := t.TempDir()
			prompts := filepath.Join(root, "prompts")
			writePath := ""
			if tc.blockWrite {
				writePath = eventPath(filepath.Join(root, rid), 1) + ".tmp"
			}
			command := func(ctx context.Context, _, _ string) *exec.Cmd {
				return exec.CommandContext(ctx, "/bin/sh", "-ec", `
					IFS= read -r bootstrap
					printf '%s\n' '{"type":"ready"}'
					IFS= read -r prompt
					printf '%s\n' "$prompt" >> "$1"
					if [ -n "$2" ]; then mkdir "$2"; fi
					printf '%s\n' "$3" '{"type":"succeeded","result":"done"}'
				`, "runner", prompts, writePath, tc.frame)
			}
			h := &Host{ctx: t.Context(), uid: "pod", root: root, active: make(map[string]*activeRun), command: command}
			m := wire.Manifest{ConversationID: cid, RunID: rid, Revision: 1, ContentID: "bound", Input: "one prompt", Tools: []string{}}
			if tc.selected {
				m.RuntimeVersion = customruntime.Version
				m.NativeTools = []string{"read"}
			}
			if _, status := h.start(m); status != http.StatusAccepted {
				t.Fatalf("first Start = %d", status)
			}
			h.Wait()
			reopened := &Host{ctx: t.Context(), uid: h.uid, root: root, command: command}
			rec, status := reopened.start(m)
			wantStatus := wire.Unknown
			if tc.failure == "" {
				wantStatus = wire.Succeeded
			}
			if status != http.StatusOK || rec.Status != wantStatus || rec.Failure != tc.failure || int(rec.EventCursor) != len(tc.wantEvents) {
				t.Fatalf("replayed Start = %d %+v", status, rec)
			}
			observed, status := reopened.observe(rid, 0)
			if status != http.StatusOK || len(observed.Events) != len(tc.wantEvents) {
				t.Fatalf("persisted events = %+v (%d)", observed.Events, status)
			}
			for i, expected := range tc.wantEvents {
				if got := observed.Events[i]; got.Type != "tool" || got.ToolName != "read" || got.Status != expected {
					t.Fatalf("event %d = %+v; want read/%s", i, got, expected)
				}
			}
			reopened.Wait()
			if data, err := os.ReadFile(prompts); err != nil || string(data) != "\"one prompt\"\n" {
				t.Fatalf("recorded prompts = %q (%v)", data, err)
			}
		})
	}
}

func TestV2BlockedResultDoesNotReachRunnerHandler(t *testing.T) {
	const rid = "00000000-0000-0000-0000-000000000002"
	const cid = "00000000-0000-0000-0000-000000000001"
	const testMCPSource = "mcp-111111111111111111111111"
	for _, tc := range []struct{ policy, mode, reason string }{
		{"deny", wire.Interactive, wire.RunCommandNotSelected},
		{"ask", wire.Unattended, wire.ResultApprovalRequiredBeforePrompt},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			for _, input := range []string{"hello", "/tool:save_result hello"} {
				root := t.TempDir()
				captured := filepath.Join(root, "bootstrap")
				var launches int
				h := &Host{ctx: t.Context(), uid: "pod", root: root, active: make(map[string]*activeRun)}
				h.command = func(ctx context.Context, _, result string) *exec.Cmd {
					launches++
					return exec.CommandContext(ctx, "/bin/sh", "-ec", `
						test -z "$2"
						IFS= read -r bootstrap
						printf '%s\n' "$bootstrap" > "$1"
						printf '%s\n' '{"type":"ready"}'
						IFS= read -r prompt
						printf '%s\n' '{"type":"succeeded","result":"done"}'
					`, "runner", captured, result)
				}
				b := customruntime.Inventory()
				b.MCPTools = []wire.MCPToolRef{{SourceID: testMCPSource, ToolName: "lookup", Policy: "allow"}}
				m := wire.Manifest{ConversationID: cid, RunID: rid, RuntimeVersion: customruntime.Version,
					DefinitionID: "policy-agent", Model: "offline/test", SystemInstructions: "test", Revision: 5, ContentID: "bound", Input: input, Mode: tc.mode,
					Tools: []string{wire.ResultTool}, ToolPolicies: map[string]string{wire.ResultTool: tc.policy}}
				if tc.policy == "deny" {
					m.MCPTools = []wire.MCPToolRef{{SourceID: testMCPSource, ToolName: "lookup", Policy: "deny"}}
				}
				h.customBundle = &b
				body, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				post := httptest.NewRequest(http.MethodPost, wire.Path+rid, bytes.NewReader(body))
				post.Header.Set(wire.PodHeader, h.uid)
				resp := httptest.NewRecorder()
				h.ServeHTTP(resp, post)
				if resp.Code != http.StatusAccepted {
					t.Fatalf("HTTP Start = %d: %s", resp.Code, resp.Body)
				}
				h.Wait()
				rec, status := h.observe(rid, 0)
				if status != http.StatusOK {
					t.Fatalf("observe = %d", status)
				}
				if input != "hello" {
					if rec.Status != wire.Failed || rec.Failure != tc.reason || launches != 0 {
						t.Fatalf("explicit blocked result: record=%+v launches=%d", rec, launches)
					}
					continue
				}
				var bootstrap wire.Manifest
				data, err := os.ReadFile(captured)
				if err != nil || json.Unmarshal(data, &bootstrap) != nil || bootstrap.Tools == nil ||
					len(bootstrap.Tools) != 0 || len(bootstrap.ToolPolicies) != 0 || rec.Status != wire.Succeeded {
					t.Fatalf("blocked result was passed to runner or failed ordinary turn: %s; %+v; %v", data, rec, err)
				}
			}
		})
	}
}
