//go:build linux

package runhost

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
)

func (h *Host) drainPath() string {
	sum := sha256.Sum256([]byte(h.uid))
	return filepath.Join(h.root, "drain-"+hex.EncodeToString(sum[:]))
}

func (h *Host) loadDrain() error {
	data, err := os.ReadFile(h.drainPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(data) != h.uid {
		return errors.New("inconsistent Run drain marker")
	}
	h.draining = true
	return nil
}

func (h *Host) beginDrain() ([]<-chan struct{}, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.draining {
		if err := durableWrite(h.drainPath(), []byte(h.uid)); err != nil {
			return nil, err
		}
		h.draining = true
	}
	wait := make([]<-chan struct{}, 0, len(h.active))
	var failure error
	for _, run := range h.active {
		run.stopping, run.releasing = true, true
		failure = errors.Join(failure, h.revokeResults(run, "release"))
		run.cancel()
		wait = append(wait, run.done)
	}
	return wait, failure
}

func (h *Host) serveDrain(w http.ResponseWriter, r *http.Request) {
	wait, err := h.beginDrain()
	if err != nil {
		http.Error(w, "Worker drain not confirmed", http.StatusServiceUnavailable)
		return
	}
	for _, done := range wait {
		select {
		case <-r.Context().Done():
			return
		case <-done:
		}
	}
	// CP reads each R through the normal paginated observation route.
	w.WriteHeader(http.StatusNoContent)
}
