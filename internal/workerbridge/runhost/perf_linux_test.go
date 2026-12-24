//go:build linux

package runhost

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

func strPtr(s string) *string { return &s }

func TestAppendEventTextDeltaValidationAndBounds(t *testing.T) {
	root := t.TempDir()
	runID := "11111111-1111-4111-8111-111111111111"
	dir := filepath.Join(root, runID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	h := &Host{ctx: t.Context(), uid: "pod-1", root: root, active: make(map[string]*activeRun)}
	run := &activeRun{
		record: record{Observation: wire.Observation{RunID: runID, PodUID: "pod-1", Status: wire.Running}},
		notify: make(chan struct{}),
	}

	// Reject orphan textDelta without prior assistant item.
	if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1", TextDelta: strPtr("orphan")}); !errors.Is(err, errInvalidRunnerFrame) {
		t.Fatalf("orphan textDelta = %v, want errInvalidRunnerFrame", err)
	}
	// Reject both text and textDelta together.
	if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1", Text: strPtr("a"), TextDelta: strPtr("b")}); !errors.Is(err, errInvalidRunnerFrame) {
		t.Fatalf("text+textDelta = %v, want errInvalidRunnerFrame", err)
	}
	// Reject assistant with neither text nor textDelta.
	if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1"}); !errors.Is(err, errInvalidRunnerFrame) {
		t.Fatalf("empty assistant = %v, want errInvalidRunnerFrame", err)
	}
	// Reject textDelta on user/tool/permission.
	for _, ev := range []wire.Event{
		{Type: "user", ID: "u1", Text: strPtr("hi"), TextDelta: strPtr("!")},
		{Type: "user", ID: "u1", TextDelta: strPtr("hi")},
		{Type: "tool", ID: "t1", Status: "running", TextDelta: strPtr("x")},
		{Type: "permission", ID: "p1", Status: "pending", TextDelta: strPtr("x")},
	} {
		if err := h.appendEvent(dir, run, ev); !errors.Is(err, errInvalidRunnerFrame) {
			t.Fatalf("non-assistant textDelta %+v = %v, want errInvalidRunnerFrame", ev, err)
		}
	}

	// Valid sequence: 64 KiB reply across 240 chunks + 1 usage-only empty textDelta.
	const totalBytes = 64 << 10
	const updates = 240
	chunkSize := totalBytes / updates
	rem := totalBytes % updates
	firstChunk := strings.Repeat("a", chunkSize+rem)
	if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1", Text: strPtr(firstChunk)}); err != nil {
		t.Fatalf("initial text: %v", err)
	}
	chunk := strings.Repeat("b", chunkSize)
	for i := 1; i < updates; i++ {
		if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1", TextDelta: strPtr(chunk)}); err != nil {
			t.Fatalf("delta %d: %v", i, err)
		}
	}
	outTokens := int64(16000)
	if err := h.appendEvent(dir, run, wire.Event{
		Type: "assistant", ID: "a1", TextDelta: strPtr(""),
		Usage: &wire.Usage{OutputTokens: &outTokens, ThinkingLevel: "low"},
	}); err != nil {
		t.Fatalf("usage-only empty delta: %v", err)
	}
	if run.EventCursor != updates+1 {
		t.Fatalf("cursor = %d, want %d", run.EventCursor, updates+1)
	}

	// Measure total encoded bytes on disk vs 64 KiB payload: must be < 2x amplification.
	var storedBytes int64
	for seq := int64(1); seq <= run.EventCursor; seq++ {
		info, err := os.Stat(eventPath(dir, seq))
		if err != nil {
			t.Fatal(err)
		}
		storedBytes += info.Size()
	}
	if int64(run.eventBytes) != storedBytes {
		t.Fatalf("event budget charged %d, stored %d", run.eventBytes, storedBytes)
	}
	if storedBytes >= 2*totalBytes {
		t.Fatalf("stored event bytes = %d (>= 2x of %d)", storedBytes, totalBytes)
	}

	// Initial full text exceeding MaxResult must be rejected without advancing cursor.
	cursorBefore := run.EventCursor
	if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a-too-big", Text: strPtr(strings.Repeat("z", wire.MaxResult+1))}); !errors.Is(err, errInvalidRunnerFrame) {
		t.Fatalf("oversized initial full text = %v, want errInvalidRunnerFrame", err)
	}
	if run.EventCursor != cursorBefore {
		t.Fatalf("rejected oversized full text advanced cursor %d -> %d", cursorBefore, run.EventCursor)
	}

	// Cumulative bound enforcement: reaching exact MaxResult succeeds, +1 byte fails.
	fill := strings.Repeat("c", wire.MaxResult-totalBytes)
	if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1", TextDelta: strPtr(fill)}); err != nil {
		t.Fatalf("exact MaxResult delta: %v", err)
	}
	if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1", TextDelta: strPtr("")}); err != nil {
		t.Fatalf("empty delta at MaxResult: %v", err)
	}
	cursorAtLimit := run.EventCursor
	if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1", TextDelta: strPtr("x")}); !errors.Is(err, errInvalidRunnerFrame) {
		t.Fatalf("delta exceeding MaxResult = %v, want errInvalidRunnerFrame", err)
	}
	if run.EventCursor != cursorAtLimit {
		t.Fatalf("rejected delta advanced cursor %d -> %d", cursorAtLimit, run.EventCursor)
	}

	// Non-prefix full text replacement resets the item's byte budget.
	if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1", Text: strPtr("reset")}); err != nil {
		t.Fatalf("full text replacement after limit: %v", err)
	}
	if err := h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1", TextDelta: strPtr("-ok")}); err != nil {
		t.Fatalf("delta after full text reset: %v", err)
	}
}

func TestRunEventBudgetStopsWithoutAnotherEvent(t *testing.T) {
	const rid = "00000000-0000-0000-0000-000000000002"
	for _, limit := range []string{"count", "bytes", "mcp", "result"} {
		t.Run(limit, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			h := &Host{ctx: ctx, uid: "pod", root: t.TempDir(), active: make(map[string]*activeRun)}
			approval := limit == "mcp" || limit == "result"
			h.command = func(ctx context.Context, _, _ string) *exec.Cmd {
				// Simulate a nearly full Run without writing thousands of files.
				h.mu.Lock()
				run := h.active[rid]
				if limit == "count" {
					run.EventCursor = maxRunEvents - 1
				} else {
					run.eventBytes = maxRunEventBytes - 200
				}
				h.mu.Unlock()
				script := `
					read -r bootstrap
					echo '{"type":"ready"}'
					read -r prompt
					echo '{"type":"event","event":{"type":"assistant","id":"first","text":"x"}}'`
				if approval {
					script += "\nread -r decision"
				} else {
					script += `
					echo '{"type":"event","event":{"type":"assistant","id":"second","text":"more than the remaining space"}}'
					echo '{"type":"succeeded","result":"wrong"}'`
				}
				return exec.CommandContext(ctx, "/bin/sh", "-ec", script)
			}
			m := wire.Manifest{RunID: rid, ConversationID: "00000000-0000-0000-0000-000000000001", Input: "test", Revision: 1, ContentID: "bound", Tools: []string{}}
			if _, status := h.start(m); status != http.StatusAccepted {
				t.Fatalf("start: %d", status)
			}
			var after int64
			if limit == "count" {
				after = maxRunEvents - 1
			}
			if approval {
				// Resolve from outside the read loop while the runner waits.
				for {
					obs, status := h.observeWait(ctx, rid, 0, time.Second, true)
					if status != http.StatusOK || ctx.Err() != nil || obs.Status == wire.Unknown {
						t.Fatalf("waiting for first event: %d %+v", status, obs)
					}
					if obs.EventCursor == 1 {
						break
					}
				}
				h.mu.Lock()
				run := h.active[rid]
				var err error
				if limit == "mcp" {
					run.mcp = &mcpApproval{CallID: "call", done: make(chan struct{})}
					err = h.decideMCP(run, "deny", "expired")
				} else {
					call := &toolCall{ExpiresAt: time.Now()}
					call.ID, call.CallID = "result", "call"
					run.reserved = 1
					err = h.decideResult(run, call, "deny", "expired")
				}
				h.mu.Unlock()
				if !errors.Is(err, errInvalidRunnerFrame) {
					t.Fatalf("approval overflow: %v", err)
				}
			}
			h.Wait()
			// load() also maps stale running records to unknown after restart.
			// Check the durable terminal record before that recovery path.
			rec, err := readRecord(filepath.Join(h.root, rid))
			if err != nil || rec.Status != wire.Unknown || rec.Failure != "runner_result_invalid_after_prompt" || rec.EventCursor != after+1 || ctx.Err() != nil {
				t.Fatalf("persisted terminal record: %+v err=%v context=%v", rec, err, ctx.Err())
			}
			obs, status := h.observe(rid, after)
			if status != http.StatusOK || obs.Status != rec.Status || obs.Failure != rec.Failure || obs.EventCursor != after+1 || len(obs.Events) != 1 || obs.Events[0].ID != "first" {
				t.Fatalf("terminal observation: %d %+v", status, obs)
			}
			if _, err := os.Stat(eventPath(filepath.Join(h.root, rid), after+2)); !os.IsNotExist(err) {
				t.Fatalf("over-limit event file: %v", err)
			}
		})
	}
}

func TestWorkerGetDeltaNegotiationAndLegacyMaterialization(t *testing.T) {
	root := t.TempDir()
	runID := "33333333-3333-4333-8333-333333333333"
	dir := filepath.Join(root, runID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	h := &Host{ctx: t.Context(), uid: "pod-1", root: root, active: make(map[string]*activeRun)}
	run := &activeRun{
		record: record{Observation: wire.Observation{RunID: runID, PodUID: "pod-1", Status: wire.Running}},
		notify: make(chan struct{}),
	}
	h.active[runID] = run
	inTok := int64(100)
	for _, ev := range []wire.Event{
		{Type: "assistant", ID: "a1", Text: strPtr("hello")},
		{Type: "assistant", ID: "a1", TextDelta: strPtr(" world")},
		{Type: "assistant", ID: "a1", TextDelta: strPtr(""), Usage: &wire.Usage{InputTokens: &inTok}},
	} {
		if err := h.appendEvent(dir, run, ev); err != nil {
			t.Fatal(err)
		}
	}

	get := func(query string, want int) wire.Observation {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, wire.Path+runID+query, nil)
		req.Header.Set(wire.PodHeader, "pod-1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("GET %s = %d (%s), want %d", query, w.Code, w.Body.String(), want)
		}
		if want != http.StatusOK {
			return wire.Observation{}
		}
		var obs wire.Observation
		if err := json.Unmarshal(w.Body.Bytes(), &obs); err != nil {
			t.Fatal(err)
		}
		return obs
	}

	// Invalid delta query fails closed with 400.
	get("?delta=bogus", http.StatusBadRequest)
	get("?delta=1&delta=0", http.StatusBadRequest)

	// New CP (?delta=1) receives compact textDelta verbatim.
	deltaObs := get("?after=1&delta=1", http.StatusOK)
	if len(deltaObs.Events) != 2 ||
		deltaObs.Events[0].Text != nil || deltaObs.Events[0].TextDelta == nil || *deltaObs.Events[0].TextDelta != " world" ||
		deltaObs.Events[1].Text != nil || deltaObs.Events[1].TextDelta == nil || *deltaObs.Events[1].TextDelta != "" || deltaObs.Events[1].Usage == nil {
		t.Fatalf("unexpected ?delta=1 observation: %+v", deltaObs.Events)
	}

	// Legacy CP (no delta param, after=1) transparently receives materialized full text.
	legacyObs := get("?after=1", http.StatusOK)
	if len(legacyObs.Events) != 2 ||
		legacyObs.Events[0].TextDelta != nil || legacyObs.Events[0].Text == nil || *legacyObs.Events[0].Text != "hello world" ||
		legacyObs.Events[1].TextDelta != nil || legacyObs.Events[1].Text == nil || *legacyObs.Events[1].Text != "hello world" || legacyObs.Events[1].Usage == nil {
		t.Fatalf("unexpected legacy materialized observation: %+v", legacyObs.Events)
	}
}

func TestObserveWaitLongPollBehavior(t *testing.T) {
	root := t.TempDir()
	runID := "22222222-2222-4222-8222-222222222222"
	dir := filepath.Join(root, runID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	h := &Host{ctx: t.Context(), uid: "pod-1", root: root, active: make(map[string]*activeRun)}
	run := &activeRun{
		record: record{Observation: wire.Observation{RunID: runID, PodUID: "pod-1", Status: wire.Running}},
		notify: make(chan struct{}),
	}
	if err := save(dir, run.record); err != nil {
		t.Fatal(err)
	}
	h.active[runID] = run

	doGet := func(ctx context.Context, query string) (*httptest.ResponseRecorder, time.Duration) {
		req := httptest.NewRequest(http.MethodGet, wire.Path+runID+query, nil).WithContext(ctx)
		req.Header.Set(wire.PodHeader, "pod-1")
		w := httptest.NewRecorder()
		start := time.Now()
		h.ServeHTTP(w, req)
		return w, time.Since(start)
	}

	// 1. Long-poll wakes quickly when an event arrives.
	go func() {
		time.Sleep(35 * time.Millisecond)
		_ = h.appendEvent(dir, run, wire.Event{Type: "assistant", ID: "a1", Text: strPtr("hello")})
	}()
	w, elapsed := doGet(t.Context(), "?after=0&waitMs=2000")
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", w.Code)
	}
	if elapsed >= 250*time.Millisecond {
		t.Fatalf("long-poll took %v, expected < 250ms wakeup", elapsed)
	}
	var obs wire.Observation
	if err := json.Unmarshal(w.Body.Bytes(), &obs); err != nil || obs.EventCursor != 1 || len(obs.Events) != 1 {
		t.Fatalf("unexpected observation %+v, err=%v", obs, err)
	}

	// 2. Unread events return immediately without waiting.
	w, elapsed = doGet(t.Context(), "?after=0&waitMs=2000")
	if w.Code != http.StatusOK || elapsed >= 150*time.Millisecond {
		t.Fatalf("unread events GET: code=%d elapsed=%v", w.Code, elapsed)
	}

	// 3. Invalid cursor returns 409 immediately without waiting.
	w, elapsed = doGet(t.Context(), "?after=5&waitMs=2000")
	if w.Code != http.StatusConflict || elapsed >= 150*time.Millisecond {
		t.Fatalf("invalid cursor GET: code=%d elapsed=%v", w.Code, elapsed)
	}

	// 4. Negative/invalid waitMs returns immediately.
	w, elapsed = doGet(t.Context(), "?after=1&waitMs=-100")
	if w.Code != http.StatusOK || elapsed >= 150*time.Millisecond {
		t.Fatalf("negative waitMs GET: code=%d elapsed=%v", w.Code, elapsed)
	}

	// 5. Terminal transition wakes a waiting long-poll immediately.
	go func() {
		time.Sleep(35 * time.Millisecond)
		h.mu.Lock()
		run.Status = wire.Succeeded
		run.Result = "hello"
		_ = save(dir, run.record)
		run.signalChangeLocked()
		delete(h.active, runID)
		h.mu.Unlock()
	}()
	w, elapsed = doGet(t.Context(), "?after=1&waitMs=2000")
	if w.Code != http.StatusOK || elapsed >= 250*time.Millisecond {
		t.Fatalf("terminal wakeup GET: code=%d elapsed=%v", w.Code, elapsed)
	}
	obs = wire.Observation{}
	if err := json.Unmarshal(w.Body.Bytes(), &obs); err != nil || obs.Status != wire.Succeeded {
		t.Fatalf("terminal observation = %+v, err=%v", obs, err)
	}

	// 6. Already-terminal Run returns immediately even with waitMs=2000.
	w, elapsed = doGet(t.Context(), "?after=1&waitMs=2000")
	if w.Code != http.StatusOK || elapsed >= 150*time.Millisecond {
		t.Fatalf("already-terminal GET: code=%d elapsed=%v", w.Code, elapsed)
	}
}
