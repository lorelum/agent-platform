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

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

type pendingControl struct {
	request     wire.Control
	fingerprint string
	done        chan struct{}
	status      int
}

type activeRun struct {
	record
	commands chan wire.Control
	pending  *pendingControl
	cancel    context.CancelFunc
	done      chan struct{}
	policy, mode string
	calls     map[string]*toolCall
	decisions chan wire.Control
	reserved  int
	stopping, releasing bool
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
		if err := os.Mkdir(dir, 0700); err != nil {
			return "", false, err
		}
		for _, name := range []string{"work", "home", "history"} {
			if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
				return "", false, err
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

func (h *Host) appendEvent(dir string, run *activeRun, event wire.Event) error {
	switch event.Type {
	case "assistant", "user":
		if event.Text == nil {
			return errors.New("missing text event")
		}
	case "tool", "permission":
	default:
		return errors.New("unknown runner event")
	}
	if event.ID == "" {
		return errors.New("missing event identity")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.appendEventLocked(dir, run, event)
}

func (h *Host) appendEventLocked(dir string, run *activeRun, event wire.Event) error {
	event.RunID = run.RunID
	event.Seq = run.EventCursor + 1
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if len(data) > wire.MaxEventBytes {
		return errors.New("runner event too large")
	}
	if err := writeAtomic(eventPath(dir, event.Seq), data); err != nil {
		return err
	}
	run.EventCursor = event.Seq
	return save(dir, run.record)
}

func (h *Host) readEvents(id string, obs *wire.Observation, after int64) error {
	high := obs.EventCursor
	obs.EventCursor = after
	dir := filepath.Join(h.root, id)
	var size int
	for seq := after + 1; seq <= high && len(obs.Events) < wire.EventPageCount; seq++ {
		data, err := os.ReadFile(eventPath(dir, seq))
		if err != nil {
			return err
		}
		if len(obs.Events) > 0 && size+len(data)+1 > wire.EventPageBytes {
			break
		}
		var event wire.Event
		if err := json.Unmarshal(data, &event); err != nil {
			return err
		}
		obs.Events = append(obs.Events, event)
		obs.EventCursor = seq
		size += len(data) + 1
	}
	obs.MoreEvents = obs.EventCursor < high
	return nil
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
	pending, status := h.control(id, req)
	if pending != nil {
		select {
		case <-r.Context().Done():
			return // the owning process can still prove the result
		case <-pending.done:
			status = pending.status
		}
	}
	w.WriteHeader(status)
}

func (h *Host) control(id string, req wire.Control) (*pendingControl, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rec, err := h.load(id)
	if err != nil || rec.ConversationID != req.ConversationID {
		return nil, http.StatusConflict
	}
	if req.Action == "permission" {
		return nil, h.reportPermission(rec, req)
	}
	body, _ := json.Marshal(req)
	hash := sha256.Sum256(body)
	fingerprint := hex.EncodeToString(hash[:])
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
	if run == nil || run.commands == nil || run.stopping || h.draining {
		return nil, http.StatusConflict
	}
	if p := run.pending; p != nil {
		if p.fingerprint == fingerprint {
			return p, 0
		}
		return nil, http.StatusConflict
	}
	if req.Action == "cancel" && run.policy != "" {
		run.stopping = true
		if err := h.revokeReports(run, "cancelled"); err != nil {
			run.cancel()
			return nil, http.StatusConflict
		}
	}
	p := &pendingControl{request: req, fingerprint: fingerprint, done: make(chan struct{})}
	run.pending = p
	run.commands <- req
	return p, 0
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
