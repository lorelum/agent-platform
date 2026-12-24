//go:build linux

package runhost

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"golang.org/x/sys/unix"
)

const (
	permissionTimeout = time.Minute
	// Include temporary publications and leftovers, not just valid IDs.
	maxResultEntries = 8 * wire.MaxArtifacts
)

var resultID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type toolCall struct {
	wire.ArtifactManifest
	ExpiresAt time.Time `json:"expiresAt,omitempty"`
	Decision  string    `json:"decision,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	timer     *time.Timer
}

func stableArtifactID(cid, rid, call string) string {
	hash := sha256.Sum256([]byte(cid + "\n" + rid + "\n" + call))
	return hex.EncodeToString(hash[:])
}

func durableWrite(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (h *Host) callPath(rid, artifactID string) string {
	return filepath.Join(h.root, rid, "call-"+artifactID+".json")
}

func (h *Host) saveCall(run *activeRun, call *toolCall) error {
	data, err := json.Marshal(call)
	if err != nil {
		return err
	}
	return durableWrite(h.callPath(run.RunID, call.ID), data)
}

func (h *Host) resultRequest(run *activeRun, a *wire.ArtifactManifest) error {
	if a == nil || !wire.ValidCallID(a.CallID) || !a.Artifact.Valid() || a.ID != stableArtifactID(run.ConversationID, run.RunID, a.CallID) || run.policy == "" {
		return errors.New("invalid result tool request")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if prior := run.calls[a.CallID]; prior != nil {
		if prior.ArtifactManifest != *a {
			return h.sendDecision(run, &toolCall{ArtifactManifest: *a, Decision: "deny", Reason: "call_conflict"})
		}
		// A duplicate with an approved decision can only use a published result.
		if prior.Decision == "allow" {
			if _, err := h.completedResult(run.record, a.ID, false); err != nil {
				return h.sendDecision(run, &toolCall{ArtifactManifest: *a, Decision: "deny", Reason: "not_delivered"})
			}
		}
		if prior.Decision != "" {
			return h.sendDecision(run, prior)
		}
		return nil
	}
	// Count distinct decisions, including refusals, independently of
	// publication slots. Retries above still recover the original decision.
	if len(run.calls) >= maxRunnerRequests {
		return errors.New("result request budget exhausted")
	}
	call := &toolCall{ArtifactManifest: *a}
	run.calls[a.CallID] = call
	switch {
	case h.draining || run.stopping || h.ctx.Err() != nil:
		return h.decideResult(run, call, "deny", "cancelled")
	case run.policy == "deny":
		return h.decideResult(run, call, "deny", "policy_denied")
	case run.policy == "ask" && run.mode != wire.Interactive:
		return h.decideResult(run, call, "deny", "unattended_approval_required")
	case run.reserved == wire.MaxArtifacts:
		return h.decideResult(run, call, "deny", "attachment_limit")
	case run.policy == "allow":
		run.reserved++
		return h.decideResult(run, call, "allow", "preauthorized")
	}
	run.reserved++
	call.ExpiresAt = time.Now().Add(permissionTimeout).UTC()
	if err := h.saveCall(run, call); err != nil {
		return err
	}
	input, _ := json.Marshal(map[string]any{"name": call.Name, "size": call.Size, "sha256": call.SHA256, "expiresAt": call.ExpiresAt})
	if err := h.appendEventLocked(filepath.Join(h.root, run.RunID), run, wire.Event{
		Type: "permission", ID: call.CallID, ToolName: wire.ResultTool, Status: "pending", Input: input,
	}); err != nil {
		return err
	}
	call.timer = time.AfterFunc(time.Until(call.ExpiresAt), func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.active[run.RunID] == run && call.Decision == "" {
			if err := h.decideResult(run, call, "deny", "expired"); err != nil {
				run.cancel()
			}
		}
	})
	return nil
}

// decideResult and Start share the bridge lock with drain. Persist the only
// decision before granting permission to publish on the result mount.
func (h *Host) decideResult(run *activeRun, call *toolCall, decision, reason string) error {
	call.Decision, call.Reason = decision, reason
	if call.timer != nil {
		call.timer.Stop()
	}
	if err := h.saveCall(run, call); err != nil {
		call.Decision, call.Reason = "", ""
		return err
	}
	if !call.ExpiresAt.IsZero() {
		if decision != "allow" {
			run.reserved--
		}
		output, _ := json.Marshal(map[string]string{"decision": decision, "reason": reason})
		if err := h.appendEventLocked(filepath.Join(h.root, run.RunID), run, wire.Event{
			Type: "permission", ID: call.CallID, ToolName: wire.ResultTool, Status: "resolved", Output: output,
		}); err != nil {
			return err
		}
	}
	return h.sendDecision(run, call)
}

func (h *Host) sendDecision(run *activeRun, call *toolCall) error {
	select {
	case run.decisions <- wire.Control{Action: "result_decision", CallID: call.CallID, Decision: call.Decision, Reason: call.Reason}:
		return nil
	default:
		return errors.New("result decision pipe unavailable")
	}
}

func (h *Host) revokeResults(run *activeRun, reason string) error {
	for _, call := range run.calls {
		if call.Decision == "" {
			if err := h.decideResult(run, call, "deny", reason); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *Host) resultPermission(rec record, req wire.Control) int {
	if !wire.ValidCallID(req.CallID) || (req.Decision != "allow" && req.Decision != "deny") || req.Input != "" || req.Reason != "" {
		return http.StatusConflict
	}
	if run := h.active[rec.RunID]; run != nil {
		if call := run.calls[req.CallID]; call != nil && call.Decision == "" {
			if run.stopping || h.draining || h.ctx.Err() != nil || call.ExpiresAt.IsZero() {
				return http.StatusConflict
			}
			if !time.Now().Before(call.ExpiresAt) {
				if err := h.decideResult(run, call, "deny", "expired"); err != nil {
					run.cancel()
				}
				return http.StatusConflict
			}
			if err := h.decideResult(run, call, req.Decision, "operator_decision"); err != nil {
				run.cancel()
				return http.StatusConflict
			}
		}
	}
	id := stableArtifactID(rec.ConversationID, rec.RunID, req.CallID)
	var call toolCall
	if readBoundedJSON(h.root, rec.RunID+"/call-"+id+".json", &call) == nil && call.CallID == req.CallID &&
		call.Reason == "operator_decision" && call.Decision == req.Decision {
		return http.StatusNoContent
	}
	return http.StatusConflict
}

func (h *Host) resultRoot() string { return filepath.Join(filepath.Dir(h.root), ".ap-omp", "result") }

// Open each existing directory without symlink traversal; the runner sees only
// the innermost directory and cannot replace an ancestor in the bridge.
func (h *Host) prepareResult(cid, rid string) (string, error) {
	root := filepath.Dir(h.root)
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = unix.Close(fd) }()
	for _, segment := range []string{".ap-omp", "result", cid, rid} {
		if err := unix.Mkdirat(fd, segment, 0700); err != nil && !errors.Is(err, unix.EEXIST) {
			return "", err
		}
		if err := unix.Fsync(fd); err != nil {
			return "", err
		}
		next, err := unix.Openat(fd, segment, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return "", err
		}
		_ = unix.Close(fd)
		fd = next
	}
	return filepath.Join(h.resultRoot(), cid, rid), nil
}

func openResultPath(root, relative string, flags uint64) (*os.File, error) {
	anchor, err := unix.Open(root, unix.O_PATH|unix.O_NOFOLLOW|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(anchor)
	fd, err := unix.Openat2(anchor, relative, &unix.OpenHow{
		Flags: flags | unix.O_CLOEXEC | unix.O_NONBLOCK, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), relative), nil
}

func openRegular(root, relative string, max int64) (*os.File, error) {
	f, err := openResultPath(root, relative, unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > max {
		f.Close()
		return nil, errors.New("invalid result file")
	}
	return f, nil
}

func readBoundedJSON(root, relative string, dest any) error {
	const max = 4096
	f, err := openRegular(root, relative, max)
	if err != nil {
		return err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, max))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return err
	}
	if d.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("additional result metadata")
	}
	return nil
}

type completedArtifact struct {
	wire.ArtifactManifest
	Contents []byte `json:"-"`
}

func (h *Host) completedResult(rec record, id string, withContents bool) (completedArtifact, error) {
	var result completedArtifact
	relative := filepath.Join(".ap-omp", "result", rec.ConversationID, rec.RunID, id)
	root := filepath.Dir(h.root)
	if err := readBoundedJSON(root, relative+"/complete.json", &result.ArtifactManifest); err != nil {
		return result, err
	}
	if result.ID != id || !result.Artifact.Valid() || !wire.ValidCallID(result.CallID) ||
		stableArtifactID(rec.ConversationID, rec.RunID, result.CallID) != id {
		return result, errors.New("invalid result identity")
	}
	var call toolCall
	if err := readBoundedJSON(h.root, rec.RunID+"/call-"+id+".json", &call); err != nil || call.Decision != "allow" || call.ArtifactManifest != result.ArtifactManifest {
		return result, errors.New("result not authorized")
	}
	f, err := openRegular(root, relative+"/report.md", result.Size)
	if err != nil {
		return result, err
	}
	defer f.Close()
	var hash []byte
	var size int64
	if withContents {
		result.Contents, err = io.ReadAll(io.LimitReader(f, result.Size+1))
		sum := sha256.Sum256(result.Contents)
		hash, size = sum[:], int64(len(result.Contents))
	} else {
		sum := sha256.New()
		size, err = io.Copy(sum, io.LimitReader(f, result.Size+1))
		hash = sum.Sum(nil)
	}
	if err != nil || size != result.Size || hex.EncodeToString(hash) != result.SHA256 {
		return result, errors.New("result bytes differ from authorized content")
	}
	return result, nil
}

func (h *Host) resultCommitted(run *activeRun, a *wire.ArtifactManifest) error {
	if run.policy == "" || a == nil || !wire.ValidCallID(a.CallID) || !a.Artifact.Valid() || a.ID != stableArtifactID(run.ConversationID, run.RunID, a.CallID) {
		return errors.New("invalid completed result reference")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, existing := range run.Artifacts {
		if existing.ID == a.ID {
			if existing == a.Artifact {
				return nil
			}
			return errors.New("immutable result reference changed")
		}
	}
	result, err := h.completedResult(run.record, a.ID, false)
	if err != nil || result.ArtifactManifest != *a || len(run.Artifacts) >= wire.MaxArtifacts {
		return fmt.Errorf("validate result publication: %w", errors.Join(err, os.ErrInvalid))
	}
	// Copy on write: an observer can encode its earlier snapshot after releasing the lock.
	run.Artifacts = append(append([]wire.Artifact(nil), run.Artifacts...), a.Artifact)
	err = save(filepath.Join(h.root, run.RunID), run.record)
	if err == nil {
		run.signalChangeLocked()
	}
	return err
}

func (h *Host) serveArtifacts(w http.ResponseWriter, r *http.Request, rid, suffix string) {
	cid, volume := r.URL.Query().Get("conversationId"), r.URL.Query().Get("volumeUid")
	if !wire.ValidID(cid) || volume == "" {
		http.NotFound(w, r)
		return
	}
	rec, err := readRecord(filepath.Join(h.root, rid))
	if err != nil || rec.RunID != rid || rec.ConversationID != cid || rec.VolumeUID != volume {
		http.Error(w, "original result scope unavailable", http.StatusGone)
		return
	}
	if suffix != "artifacts" {
		id := strings.TrimPrefix(suffix, "artifacts/")
		if !resultID.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		result, err := h.completedResult(rec, id, true)
		if err != nil {
			http.Error(w, "result missing or damaged", http.StatusGone)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(result.Contents)
		return
	}
	artifacts := []wire.Artifact{}
	dir, err := openResultPath(filepath.Dir(h.root), filepath.Join(".ap-omp", "result", cid, rid), unix.O_RDONLY|unix.O_DIRECTORY)
	if err == nil {
		defer dir.Close()
		entries, err := dir.ReadDir(maxResultEntries + 1)
		if len(entries) > maxResultEntries || (err != nil && !errors.Is(err, io.EOF)) {
			http.Error(w, "unreadable result directory", http.StatusGone)
			return
		}
		for _, e := range entries {
			if !resultID.MatchString(e.Name()) {
				continue
			}
			result, err := h.completedResult(rec, e.Name(), false)
			if err != nil || len(artifacts) == wire.MaxArtifacts {
				http.Error(w, "invalid published result", http.StatusGone)
				return
			}
			artifacts = append(artifacts, result.Artifact)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		http.Error(w, "unreadable result directory", http.StatusGone)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(artifacts)
}
