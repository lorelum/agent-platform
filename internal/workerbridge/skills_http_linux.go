package workerbridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"
	"unicode/utf8"
)

const (
	skillsEndpoint      = "/v1/skills"
	maxSkillsJSON       = 32 << 10
	skillsPodUIDHeader  = "X-AP-Worker-Pod-UID"
	skillsVersionHeader = "X-AP-Worker-Skills-Version"
)

type skillsSelection struct {
	Mode  string      `json:"mode"`
	Names skillNames  `json:"skills"`
}

type skillNames []*string

func (s skillsSelection) valid() bool {
	return s.Mode == "all" && s.Names == nil || s.Mode == "custom" && s.Names.valid()
}

func (names skillNames) valid() bool {
	if names == nil {
		return false
	}
	for _, name := range names {
		if name == nil {
			return false
		}
	}
	return true
}

func (names skillNames) contains(want string) bool {
	for _, name := range names {
		if *name == want {
			return true
		}
	}
	return false
}

type skillsRequest struct {
	PodUID            string           `json:"podUid"`
	Op                string           `json:"op"`
	Selection         skillsSelection  `json:"selection"`
	PreviousSelection *skillsSelection `json:"previousSelection"`
	ConfirmedRemovals skillNames       `json:"confirmedRemovals"`
}

func (r skillsRequest) valid() bool {
	if r.PodUID == "" || !r.Selection.valid() {
		return false
	}
	switch r.Op {
	case "save":
		return r.PreviousSelection != nil && r.PreviousSelection.valid() && r.ConfirmedRemovals.valid()
	case "status", "reconcile", "uninstall":
		return r.PreviousSelection == nil && r.ConfirmedRemovals == nil
	default:
		return false
	}
}

type skillOperation struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type skillsStatus struct {
	State     string           `json:"state"`
	Ops       []skillOperation `json:"ops"`
	Available []string         `json:"available"`
	Installed []string         `json:"installed"`
}

type skillConfirmation struct {
	Removals []string `json:"removals"`
}

type skillsReply struct {
	PodUID string       `json:"podUid"`
	Status skillsStatus `json:"status"`
}

type skillsSaveReply struct {
	skillsReply
	Confirmation *skillConfirmation `json:"confirmationRequired"`
}

func (b *bridge) serveSkills(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		b.serveSkillsCapability(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "HEAD, POST")
		http.Error(w, "HEAD or POST required", http.StatusMethodNotAllowed)
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		http.Error(w, "JSON required", http.StatusUnsupportedMediaType)
		return
	}
	if b.ctx.Err() != nil || !b.skillsBusy.CompareAndSwap(false, true) {
		http.Error(w, "Worker skills unavailable", http.StatusServiceUnavailable)
		return
	}
	defer b.skillsBusy.Store(false)

	deadline := time.Now().Add(startLimit)
	response := http.NewResponseController(w)
	if err := response.SetReadDeadline(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
		http.Error(w, "Worker skills unavailable", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSkillsJSON))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "Skills request exceeds size limit", http.StatusRequestEntityTooLarge)
		return
	}
	var req skillsRequest
	if err != nil || !utf8.Valid(body) || decodeControl(body, &req) != nil || !req.valid() {
		http.Error(w, "Invalid skills request", http.StatusBadRequest)
		return
	}
	if req.PodUID != b.uid {
		http.Error(w, "Worker target mismatch", http.StatusConflict)
		return
	}

	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	stop := context.AfterFunc(b.ctx, cancel)
	defer stop()
	store, err := b.openSkills()
	if err != nil {
		http.Error(w, "Worker skills unavailable", http.StatusServiceUnavailable)
		return
	}
	defer store.close()
	status, confirmation, err := store.apply(ctx, req)
	if errors.Is(err, errSkillsConflict) {
		http.Error(w, "Worker skill files conflict with managed content", http.StatusUnprocessableEntity)
		return
	}
	if err != nil {
		http.Error(w, "Worker skills unavailable", http.StatusServiceUnavailable)
		return
	}
	reply := skillsReply{PodUID: b.uid, Status: status}
	var payload []byte
	if req.Op == "save" {
		payload, err = json.Marshal(skillsSaveReply{skillsReply: reply, Confirmation: confirmation})
	} else {
		payload, err = json.Marshal(reply)
	}
	if err != nil || len(payload) > maxSkillsJSON {
		http.Error(w, "Worker skills unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(payload)
}

func (b *bridge) serveSkillsCapability(w http.ResponseWriter, r *http.Request) {
	uid := r.URL.Query()["podUid"]
	if len(uid) != 1 || uid[0] == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if uid[0] != b.uid {
		w.WriteHeader(http.StatusConflict)
		return
	}
	if b.ctx.Err() != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	store, err := b.openSkills()
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	store.close()
	w.Header().Set(skillsPodUIDHeader, b.uid)
	w.Header().Set(skillsVersionHeader, "1")
	w.WriteHeader(http.StatusNoContent)
}
