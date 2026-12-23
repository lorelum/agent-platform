//go:build linux

package runhost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

const (
	// A ten-minute turn at 250 ms/update uses 2400 events before tool
	// transitions. Bound inode use and encoded bytes independently.
	maxRunEvents     = 4096
	maxRunEventBytes = 32 << 20
	controlWait      = 6 * time.Second
)

type pendingControl struct {
	request     wire.Control
	fingerprint string
	done        chan struct{}
	status      int
}

type activeRun struct {
	record
	commands          chan wire.Control
	pending           *pendingControl
	cancel            context.CancelFunc
	done              chan struct{}
	notify            chan struct{} // closed and replaced on event/status updates; guarded by Host.mu
	assistantBytes    map[string]int
	eventBytes        int
	eventLimitHit     bool
	policy, mode      string
	mcp               *mcpApproval
	mcpDispatched     bool
	cancelModelMCP    context.CancelFunc
	calls             map[string]*toolCall
	decisions         chan wire.Control
	reserved          int
	stopping, releasing bool
	promptAttempted, prePromptCancel bool // guarded by Host.mu
}

func (r *activeRun) signalChangeLocked() {
	if r.notify != nil {
		close(r.notify)
		r.notify = make(chan struct{})
	}
}

func (r *activeRun) finishControl(status int) {
	if r.pending != nil {
		r.pending.status = status
		close(r.pending.done)
		r.pending = nil
	}
}

func (h *Host) conversationDirectory(m wire.Manifest) (string, bool, error) {
	root := filepath.Join(h.root, "conversations")
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", false, err
	}
	dir := filepath.Join(root, m.ConversationID)
	if m.PreviousRunID == "" {
		// A previous pre-prompt cancellation may have set up these
		// directories. With no predecessor the SDK creates fresh history.
		for _, path := range [...]string{dir, filepath.Join(dir, "work"), filepath.Join(dir, "home"), filepath.Join(dir, "history")} {
			if err := os.Mkdir(path, 0700); err != nil {
				if !errors.Is(err, os.ErrExist) {
					return "", false, err
				}
				info, err := os.Lstat(path)
				if err != nil {
					return "", false, err
				}
				if !info.IsDir() {
					return "", false, errors.New("conversation state is not a directory")
				}
			}
		}
		return dir, false, nil
	}
	prevDir := filepath.Join(h.root, m.PreviousRunID)
	prev, err := readRecord(prevDir)
	if err != nil || prev.RunID != m.PreviousRunID || (prev.ConversationID != "" && prev.ConversationID != m.ConversationID) ||
		(prev.Status != wire.Succeeded && prev.Status != wire.Cancelled && prev.Status != wire.Failed) {
		return "", false, errors.New("no preceding terminal history")
	}
	if prev.ConversationID == "" {
		// #475 used the first Run directory for its SDK state. Move nothing:
		// keep that directory as this conversation's anchor on the OMP volume.
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", false, err
		}
		anchor := filepath.Join(dir, "legacy-run")
		old, err := os.ReadFile(anchor)
		if errors.Is(err, os.ErrNotExist) {
			err = writeAtomic(anchor, []byte(m.PreviousRunID))
			old = []byte(m.PreviousRunID)
		}
		if err != nil || string(old) != m.PreviousRunID {
			return "", false, errors.New("legacy history anchor differs")
		}
		return prevDir, true, nil
	}
	anchor, err := os.ReadFile(filepath.Join(dir, "legacy-run"))
	if err == nil && wire.ValidID(string(anchor)) {
		return filepath.Join(h.root, string(anchor)), false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", false, errors.New("history anchor unavailable")
	}
	return dir, false, nil
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func eventPath(dir string, seq int64) string {
	return filepath.Join(dir, fmt.Sprintf("event-%d.json", seq))
}

var errInvalidRunnerFrame = errors.New("invalid runner frame")

func (h *Host) appendEvent(dir string, run *activeRun, event wire.Event) error {
	switch event.Type {
	case "user":
		if event.Text == nil || event.TextDelta != nil {
			return fmt.Errorf("%w: invalid user text event", errInvalidRunnerFrame)
		}
	case "assistant":
		if (event.Text == nil) == (event.TextDelta == nil) {
			return fmt.Errorf("%w: assistant event must carry text or textDelta", errInvalidRunnerFrame)
		}
	case "tool":
		if event.TextDelta != nil {
			return fmt.Errorf("%w: tool event cannot carry textDelta", errInvalidRunnerFrame)
		}
		switch event.Status {
		case "running", "completed", "failed":
		default:
			return fmt.Errorf("%w: unknown tool event status", errInvalidRunnerFrame)
		}
	case "permission":
		if event.TextDelta != nil {
			return fmt.Errorf("%w: permission event cannot carry textDelta", errInvalidRunnerFrame)
		}
	default:
		return fmt.Errorf("%w: unknown event type", errInvalidRunnerFrame)
	}
	if event.ID == "" {
		return fmt.Errorf("%w: missing event identity", errInvalidRunnerFrame)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.appendEventLocked(dir, run, event)
}

// Approval and tool callbacks can fail outside the runner's read loop.
// Stop that loop as well; run() saves the terminal record without an event.
func (run *activeRun) exhaustEvents() error {
	if !run.eventLimitHit {
		run.eventLimitHit = true
		run.stopping = true
		run.cancel()
	}
	return fmt.Errorf("%w: Run event budget exhausted", errInvalidRunnerFrame)
}

func (h *Host) appendEventLocked(dir string, run *activeRun, event wire.Event) error {
	if run.eventLimitHit || run.EventCursor >= maxRunEvents {
		return run.exhaustEvents()
	}
	var nextAssistantBytes int
	trackAssistant := event.Type == "assistant"
	if trackAssistant {
		if event.TextDelta != nil {
			prev, ok := run.assistantBytes[event.ID]
			if !ok {
				return fmt.Errorf("%w: assistant textDelta without prior item", errInvalidRunnerFrame)
			}
			nextAssistantBytes = prev + len(*event.TextDelta)
		} else if event.Text != nil {
			nextAssistantBytes = len(*event.Text)
		}
		if nextAssistantBytes > wire.MaxResult {
			return fmt.Errorf("%w: assistant text exceeds result limit", errInvalidRunnerFrame)
		}
	}
	event.RunID = run.RunID
	event.Seq = run.EventCursor + 1
	data, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("%w: encode event: %w", errInvalidRunnerFrame, err)
	}
	if len(data) > wire.MaxEventBytes {
		return fmt.Errorf("%w: event too large", errInvalidRunnerFrame)
	}
	if len(data) > maxRunEventBytes-run.eventBytes {
		return run.exhaustEvents()
	}
	if err := writeAtomic(eventPath(dir, event.Seq), data); err != nil {
		return err
	}
	run.eventBytes += len(data)
	if trackAssistant {
		if run.assistantBytes == nil {
			run.assistantBytes = make(map[string]int)
		}
		run.assistantBytes[event.ID] = nextAssistantBytes
	}
	run.EventCursor = event.Seq
	err = save(dir, run.record)
	if err == nil {
		run.signalChangeLocked()
	}
	return err
}

func (h *Host) readEvents(id string, obs *wire.Observation, after int64, eventDelta bool) error {
	high := obs.EventCursor
	obs.EventCursor = after
	dir := filepath.Join(h.root, id)
	var assistantText map[string]string
	if !eventDelta {
		assistantText = make(map[string]string)
	}
	var size int
	for seq := after + 1; seq <= high && len(obs.Events) < wire.EventPageCount; seq++ {
		data, err := os.ReadFile(eventPath(dir, seq))
		if err != nil {
			return err
		}
		var event wire.Event
		if err := json.Unmarshal(data, &event); err != nil {
			return err
		}
		wireSize := len(data)
		if !eventDelta && event.Type == "assistant" {
			if event.Text != nil {
				assistantText[event.ID] = *event.Text
			} else if event.TextDelta != nil {
				base, ok := assistantText[event.ID]
				if !ok && after > 0 {
					base, err = reconstructWorkerAssistantText(dir, after, event.ID)
					if err != nil {
						return err
					}
				}
				full := base + *event.TextDelta
				assistantText[event.ID] = full
				event.Text = &full
				event.TextDelta = nil
				encoded, err := json.Marshal(event)
				if err != nil {
					return err
				}
				wireSize = len(encoded)
			}
		}
		if len(obs.Events) > 0 && size+wireSize+1 > wire.EventPageBytes {
			break
		}
		obs.Events = append(obs.Events, event)
		obs.EventCursor = seq
		size += wireSize + 1
	}
	obs.MoreEvents = obs.EventCursor < high
	return nil
}

func reconstructWorkerAssistantText(dir string, uptoSeq int64, itemID string) (string, error) {
	var deltas []string
	var base string
	for seq := uptoSeq; seq >= 1; seq-- {
		data, err := os.ReadFile(eventPath(dir, seq))
		if err != nil {
			return "", err
		}
		var ev wire.Event
		if err := json.Unmarshal(data, &ev); err != nil {
			return "", err
		}
		if ev.Type != "assistant" || ev.ID != itemID {
			continue
		}
		if ev.Text != nil {
			base = *ev.Text
			break
		}
		if ev.TextDelta != nil {
			deltas = append(deltas, *ev.TextDelta)
		}
	}
	if len(deltas) == 0 {
		return base, nil
	}
	var b strings.Builder
	b.WriteString(base)
	for i := len(deltas) - 1; i >= 0; i-- {
		b.WriteString(deltas[i])
	}
	return b.String(), nil
}

func receiptPath(dir, id string) string {
	hash := sha256.Sum256([]byte(id))
	return filepath.Join(dir, "control-"+hex.EncodeToString(hash[:])+".json")
}

func (h *Host) serveControl(w http.ResponseWriter, r *http.Request, id string) {
	var req wire.Control
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, wire.MaxManifest))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || d.Decode(new(json.RawMessage)) != io.EOF || !wire.ValidID(req.ConversationID) ||
		req.MessageID == "" || len(req.MessageID) > 128 || (req.Action != "steer" && req.Action != "cancel" && req.Action != "permission") {
		http.Error(w, "invalid Run control", http.StatusUnprocessableEntity)
		return
	}
	revision, _ := strconv.ParseInt(r.Header.Get(wire.ControlRevisionHeader), 10, 64)
	contentID := r.Header.Get(wire.ControlContentHeader)
	pending, status := h.control(id, req, revision, contentID)
	if pending != nil {
		// CP shares an 8s admission context across lookup, control and receipt.
		// Bound only this waiter, not the operation or its durable receipt.
		deadline := time.Now().Add(controlWait)
		if err := http.NewResponseController(w).SetWriteDeadline(deadline.Add(time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			w.WriteHeader(http.StatusConflict)
			return
		}
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return // the owning process can still prove the result
		case <-timer.C:
			status = http.StatusConflict
		case <-pending.done:
			status = pending.status
		}
	}
	w.WriteHeader(status)
}

func (h *Host) control(id string, req wire.Control, revision int64, contentID string) (*pendingControl, int) {
	if req.Action == "steer" && wire.ReservedRunCommand(req.Input) {
		return nil, http.StatusConflict
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	body, _ := json.Marshal(req)
	hash := sha256.Sum256(body)
	fingerprint := hex.EncodeToString(hash[:])
	rec, err := h.load(id)
	if errors.Is(err, os.ErrNotExist) && req.Action == "cancel" && revision > 0 && contentID != "" && !h.draining {
		// Mkdir is the same claim fence Start uses. A partial claim is not absence.
		dir := filepath.Join(h.root, id)
		if err := os.Mkdir(dir, 0700); err != nil {
			return nil, http.StatusConflict
		}
		root, err := os.Open(h.root)
		if err != nil {
			return nil, http.StatusConflict
		}
		if err := errors.Join(root.Sync(), root.Close()); err != nil {
			return nil, http.StatusConflict
		}
		rec = record{
			Observation: wire.Observation{RunID: id, PodUID: h.uid, Revision: revision, ContentID: contentID},
			ConversationID: req.ConversationID,
		}
		return nil, savePrePromptCancel(dir, &rec, fingerprint)
	}
	if err != nil || rec.ConversationID != req.ConversationID ||
		(revision > 0 && (rec.Revision != revision || rec.ContentID != contentID)) {
		return nil, http.StatusConflict
	}
	if rec.PrePromptControl != "" {
		if rec.PrePromptControl == fingerprint {
			return nil, http.StatusNoContent
		}
		return nil, http.StatusConflict
	}
	if req.Action == "permission" {
		if req.CallID == mcpCallID(id) || strings.HasPrefix(req.CallID, modelMCPCallPrefix) || strings.HasPrefix(req.CallID, customToolCallPrefix) {
			return nil, h.mcpPermission(rec, req)
		}
		return nil, h.resultPermission(rec, req)
	}
	data, err := os.ReadFile(receiptPath(filepath.Join(h.root, id), req.MessageID))
	if err == nil {
		if string(data) == fingerprint {
			return nil, http.StatusNoContent
		}
		return nil, http.StatusConflict
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, http.StatusConflict
	}
	run := h.active[id]
	if run == nil || h.draining {
		return nil, http.StatusConflict
	}
	if p := run.pending; p != nil {
		if p.fingerprint == fingerprint {
			return p, 0
		}
		return nil, http.StatusConflict
	}
	if run.stopping {
		return nil, http.StatusConflict
	}
	if req.Action == "cancel" && !run.promptAttempted && !run.mcpDispatched {
		p := &pendingControl{request: req, fingerprint: fingerprint, done: make(chan struct{})}
		run.pending, run.prePromptCancel, run.stopping = p, true, true
		run.cancel()
		return p, 0
	}
	if run.commands == nil {
		return nil, http.StatusConflict
	}
	if req.Action == "cancel" && run.policy != "" {
		run.stopping = true
		if err := h.revokeResults(run, "cancelled"); err != nil {
			run.cancel()
			return nil, http.StatusConflict
		}
	}
	if req.Action == "cancel" && run.cancelModelMCP != nil {
		run.cancelModelMCP()
	}
	p := &pendingControl{request: req, fingerprint: fingerprint, done: make(chan struct{})}
	run.pending = p
	run.commands <- req
	return p, 0
}

func savePrePromptCancel(dir string, rec *record, fingerprint string) int {
	rec.Status, rec.Result, rec.Failure = wire.Cancelled, "", wire.CancelledBeforePrompt
	rec.PrePromptControl = fingerprint
	body, err := json.Marshal(rec)
	if err != nil || durableWrite(filepath.Join(dir, "observation.json"), body) != nil {
		return http.StatusConflict
	}
	return http.StatusNoContent
}

func (h *Host) acknowledge(dir string, run *activeRun, frame wire.Frame) {
	h.mu.Lock()
	p := run.pending
	if p == nil || p.request.MessageID != frame.MessageID {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	status := http.StatusConflict
	if frame.Type == "control_accepted" {
		err := error(nil)
		if p.request.Action == "steer" {
			text := p.request.Input
			err = h.appendEvent(dir, run, wire.Event{Type: "user", ID: p.request.MessageID, Text: &text})
		}
		if err == nil {
			err = writeAtomic(receiptPath(dir, p.request.MessageID), []byte(p.fingerprint))
		}
		if err == nil {
			status = http.StatusNoContent
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	// Persisted evidence survives disconnect. On a write failure, retire the
	// control pipe so an ambiguous live effect cannot be delivered a second time.
	if frame.Type == "control_accepted" && status != http.StatusNoContent {
		run.commands = nil
	}
	run.finishControl(status)
}
