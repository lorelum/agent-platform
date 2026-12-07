//go:build linux

// Package runhost owns one-shot OMP SDK processes independently of HTTP requests.
package runhost

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
)

const (
	residentState  = "/var/lib/omp-state"
	residentRunner = "/opt/agents/omp/runner/run.ts"
	capacity       = 8
)

type Host struct {
	ctx       context.Context
	uid, root string
	command   func(context.Context, string) *exec.Cmd
	mu        sync.Mutex // serializes the durable claim, active map, and shutdown admission
	active    map[string]record
	work      sync.WaitGroup
}

type record struct {
	wire.Observation
	Fingerprint string `json:"fingerprint"`
}

// Resident opens the Run host only on a Worker with the OMP assets and state.
func Resident(ctx context.Context, uid string, command func(context.Context, string) *exec.Cmd) (*Host, error) {
	if _, err := os.Stat(residentRunner); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("check resident Run entry: %w", err)
	}
	root := filepath.Join(residentState, "agent-runs")
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("open agent run state on OMP volume: %w", err)
	}
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("agent run state is not a directory")
	}
	return &Host{ctx: ctx, uid: uid, root: root, command: command, active: make(map[string]record)}, nil
}

// Wait joins processes after the owning bridge context is canceled.
func (h *Host) Wait() {
	h.mu.Lock()
	h.mu.Unlock() // synchronize with the last admitted Start
	h.work.Wait()
}

func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, wire.Path)
	if !wire.ValidID(id) {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get(wire.PodHeader) != h.uid {
		http.Error(w, "Worker Pod UID mismatch", http.StatusConflict)
		return
	}
	var rec record
	var status int
	switch r.Method {
	case http.MethodHead:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet:
		rec, status = h.observe(id)
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, wire.MaxManifest)
		var m wire.Manifest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&m); err != nil || dec.Decode(new(json.RawMessage)) != io.EOF ||
			m.RunID != id || !wire.ValidID(m.ConversationID) || m.DefinitionID == "" || m.Revision <= 0 || m.ContentID == "" ||
			m.Model == "" || m.SystemInstructions == "" || m.Input == "" || m.Tools == nil || len(m.Tools) != 0 {
			http.Error(w, "invalid Agent Run manifest", http.StatusUnprocessableEntity)
			return
		}
		rec, status = h.start(m)
	default:
		w.Header().Set("Allow", "HEAD, GET, POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if status != http.StatusOK && status != http.StatusAccepted {
		http.Error(w, http.StatusText(status), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(rec.Observation)
}

func (h *Host) load(id string) (record, error) {
	if rec, ok := h.active[id]; ok {
		return rec, nil
	}
	raw, err := os.ReadFile(filepath.Join(h.root, id, "observation.json"))
	if err != nil {
		return record{}, err
	}
	var rec record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return record{}, err
	}
	if rec.PodUID != h.uid || rec.RunID != id {
		return record{}, os.ErrNotExist
	}
	if rec.Status == wire.Starting || rec.Status == wire.Running {
		rec.Status, rec.Failure = wire.Unknown, "worker_supervisor_interrupted"
	}
	return rec, nil
}

func (h *Host) observe(id string) (record, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rec, err := h.load(id)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return record{}, http.StatusNotFound
	case err != nil:
		log.Printf("agent-run runId=%s observation_unreadable", id)
		return record{}, http.StatusInternalServerError
	default:
		return rec, http.StatusOK
	}
}

func (h *Host) start(m wire.Manifest) (record, int) {
	body, _ := json.Marshal(m)
	fingerprint := sha256.Sum256(body)
	rec := record{Observation: wire.Observation{RunID: m.RunID, PodUID: h.uid, Revision: m.Revision, ContentID: m.ContentID, Status: wire.Starting}, Fingerprint: hex.EncodeToString(fingerprint[:])}
	h.mu.Lock()
	defer h.mu.Unlock()
	if prev, err := h.load(m.RunID); err == nil {
		if prev.Fingerprint != rec.Fingerprint {
			return record{}, http.StatusConflict
		}
		return prev, http.StatusOK
	} else if !errors.Is(err, os.ErrNotExist) {
		return record{}, http.StatusInternalServerError
	}
	if h.ctx.Err() != nil || len(h.active) >= capacity {
		return record{}, http.StatusTooManyRequests
	}
	dir := filepath.Join(h.root, m.RunID)
	// A directory is a claim even if the supervisor stopped before recording it.
	if err := os.Mkdir(dir, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return record{}, http.StatusConflict
		}
		return record{}, http.StatusInternalServerError
	}
	if err := save(dir, rec); err != nil {
		log.Printf("agent-run runId=%s claim_not_saved", m.RunID)
		return record{}, http.StatusInternalServerError
	}
	h.active[m.RunID] = rec
	h.work.Add(1)
	log.Printf("agent-run runId=%s conversationId=%s revision=%d status=starting", m.RunID, m.ConversationID, m.Revision)
	go h.run(dir, m, rec)
	return rec, http.StatusAccepted
}

func save(dir string, rec record) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "observation.tmp")
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "observation.json"))
}

func (h *Host) run(dir string, m wire.Manifest, rec record) {
	defer h.work.Done()
	rec.Status, rec.Report, rec.Failure = h.execute(dir, m, rec)
	h.mu.Lock()
	defer h.mu.Unlock()
	defer delete(h.active, m.RunID)
	if err := save(dir, rec); err != nil {
		log.Printf("agent-run runId=%s terminal_observation_not_saved", m.RunID)
		return
	}
	log.Printf("agent-run runId=%s status=%s failure=%s", m.RunID, rec.Status, rec.Failure)
}

func (h *Host) execute(dir string, m wire.Manifest, rec record) (status, report, failure string) {
	cwd, home, history := filepath.Join(dir, "work"), filepath.Join(dir, "home"), filepath.Join(dir, "history")
	for _, path := range []string{cwd, home, history} {
		if err := os.Mkdir(path, 0700); err != nil {
			return wire.Failed, "", "run_directory_unavailable"
		}
	}
	ctx, cancel := context.WithTimeout(h.ctx, wire.RunTimeout)
	defer cancel()
	cmd := h.command(ctx, dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return wire.Failed, "", "runner_pipe_failed"
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return wire.Failed, "", "runner_pipe_failed"
	}
	// The runner returns bounded failure codes. SDK diagnostics can include provider credentials.
	if err := cmd.Start(); err != nil {
		return wire.Failed, "", "runner_start_failed"
	}
	defer func() {
		_ = stdin.Close()
		if ctx.Err() == nil {
			_ = cmd.Cancel()
		}
		_ = cmd.Wait()
	}()
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 4096), wire.MaxReport*6+4096)
	encoder := json.NewEncoder(stdin)
	bootstrap := struct {
		Model              string   `json:"model"`
		SystemInstructions string   `json:"systemInstructions"`
		Tools              []string `json:"tools"`
	}{Model: m.Model, SystemInstructions: m.SystemInstructions, Tools: m.Tools}
	if err := encoder.Encode(bootstrap); err != nil {
		return wire.Failed, "", "runner_bootstrap_failed"
	}
	first, err := readFrame(scan)
	if err != nil || first.Type != "ready" {
		if first.Type == "failed" {
			return wire.Failed, "", failureCode(first.Failure)
		}
		return wire.Failed, "", "runner_not_ready"
	}
	rec.Status = wire.Running
	h.mu.Lock()
	err = save(dir, rec)
	if err == nil {
		h.active[m.RunID] = rec
	}
	h.mu.Unlock()
	if err != nil {
		return wire.Failed, "", "ready_observation_not_saved"
	}
	log.Printf("agent-run runId=%s status=ready", m.RunID)
	if err := encoder.Encode(m.Input); err != nil {
		return wire.Unknown, "", "prompt_delivery_unknown"
	}
	_ = stdin.Close()
	log.Printf("agent-run runId=%s prompt_sent=1", m.RunID)
	final, err := readFrame(scan)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return wire.Unknown, "", "runner_timed_out_after_prompt"
		}
		return wire.Unknown, "", "runner_result_missing_after_prompt"
	}
	switch final.Type {
	case "succeeded":
		if strings.TrimSpace(final.Report) != "" && len(final.Report) <= wire.MaxReport {
			return wire.Succeeded, final.Report, ""
		}
	case "failed":
		return wire.Failed, "", failureCode(final.Failure)
	}
	return wire.Unknown, "", "runner_result_invalid_after_prompt"
}

func failureCode(code string) string {
	switch code {
	case "model_not_configured", "sdk_setup_failed", "sdk_tools_present", "model_request_failed", "empty_report", "report_too_large", "history_write_failed":
		return code
	default:
		return "runner_failed"
	}
}

func readFrame(scan *bufio.Scanner) (wire.Frame, error) {
	var frame wire.Frame
	if !scan.Scan() {
		if err := scan.Err(); err != nil {
			return frame, err
		}
		return frame, io.EOF
	}
	return frame, json.Unmarshal(scan.Bytes(), &frame)
}
