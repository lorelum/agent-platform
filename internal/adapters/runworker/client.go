// Package runworker is the authenticated CP client for Worker-owned Agent Runs.
package runworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
)

type workerStore interface {
	GetContainer(context.Context, string) (environment.Container, error)
}

type workerCluster interface {
	AgentRunEndpoint(context.Context, string, environment.K8sRefs, string) (string, string, http.RoundTripper, error)
}

type Workers struct {
	store   workerStore
	cluster workerCluster
}

func New(store workerStore, cluster workerCluster) *Workers {
	return &Workers{store: store, cluster: cluster}
}

func (w *Workers) ConversationAvailable(ctx context.Context, scope agentrun.Scope) error {
	// HEAD uses a syntactically valid Run ID without creating a claim.
	const probe = "00000000-0000-0000-0000-000000000000"
	t, err := w.target(ctx, agentrun.Job{Run: agentrun.Run{WorkerID: scope.WorkerID}, Owner: scope.Owner, PodUID: scope.PodUID})
	if err != nil {
		return err
	}
	resp, err := t.exchange(ctx, http.MethodHead, probe, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("X-AP-Agent-Conversations") != "1" {
		return agentrun.ErrUnavailable
	}
	return nil
}

func (w *Workers) Target(ctx context.Context, job agentrun.Job) (agentrun.Target, error) {
	return w.target(ctx, job)
}

func (w *Workers) target(ctx context.Context, job agentrun.Job) (*target, error) {
	worker, err := w.store.GetContainer(ctx, job.WorkerID)
	if err != nil {
		if job.PodUID != "" && errors.Is(err, apperr.ErrNotFound) {
			return nil, agentrun.ErrPodReplaced
		}
		return nil, err
	}
	var refs environment.K8sRefs
	if worker.OwnerUserID != job.Owner || json.Unmarshal([]byte(worker.K8sRefsJSON), &refs) != nil || refs.Combination == nil {
		return nil, apperr.ErrNotFound
	}
	if _, omp := refs.Combination.Agents["omp"]; !omp {
		return nil, apperr.ErrConflict
	}
	if job.PodUID == "" && worker.Status != environment.StatusRunning {
		return nil, environment.ErrRuntimeUnavailable
	}
	uid, url, conn, err := w.cluster.AgentRunEndpoint(ctx, worker.ID, refs, job.PodUID)
	if errors.Is(err, environment.ErrBridgeTargetChanged) {
		return nil, agentrun.ErrPodReplaced
	}
	if err != nil {
		return nil, err
	}
	t := &target{uid: uid, url: url + wire.Path, conn: conn}
	if job.PodUID == "" {
		// Check the authenticated Run route before CP binds a revision and dispatches.
		if _, err := t.request(ctx, http.MethodHead, job.RunID, nil); err != nil {
			return nil, err
		}
	}
	return t, nil
}

type target struct {
	uid, url string
	conn     http.RoundTripper
}

func (t *target) PodUID() string { return t.uid }

func (t *target) Start(ctx context.Context, manifest wire.Manifest) (wire.Observation, error) {
	body, err := json.Marshal(manifest)
	if err != nil {
		return wire.Observation{}, fmt.Errorf("encode Agent Run manifest: %w", err)
	}
	return t.request(ctx, http.MethodPost, manifest.RunID, bytes.NewReader(body))
}

func (t *target) Observe(ctx context.Context, id string) (wire.Observation, error) {
	return t.request(ctx, http.MethodGet, id, nil)
}
func (t *target) ObserveEvents(ctx context.Context, id string, after int64) (wire.Observation, error) {
	return t.request(ctx, http.MethodGet, id+"?after="+strconv.FormatInt(after, 10), nil)
}

func (t *target) Control(ctx context.Context, id string, control wire.Control) error {
	body, err := json.Marshal(control)
	if err != nil {
		return fmt.Errorf("encode Run control: %w", err)
	}
	resp, err := t.exchange(ctx, http.MethodPost, id+"/control", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("Worker control acceptance not proven: %w", apperr.ErrConflict)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return apperr.ErrConflict
	}
	return nil
}

func (t *target) request(ctx context.Context, method, id string, body io.Reader) (wire.Observation, error) {
	var obs wire.Observation
	resp, err := t.exchange(ctx, method, id, body)
	if err != nil {
		return obs, err
	}
	defer resp.Body.Close()
	if method == http.MethodHead && resp.StatusCode == http.StatusNoContent {
		return obs, nil
	}
	if method == http.MethodPost && resp.StatusCode == http.StatusTooManyRequests && resp.Header.Get(wire.UnclaimedHeader) == "1" {
		return obs, agentrun.ErrStartUnclaimed
	}
	if method == http.MethodPost && (resp.StatusCode == http.StatusUnprocessableEntity || resp.StatusCode == http.StatusTooManyRequests) {
		return obs, agentrun.ErrStartRejected
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return obs, fmt.Errorf("Agent Run Worker HTTP status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, wire.MaxReport*6+wire.EventPageBytes+4096)).Decode(&obs); err != nil {
		return obs, fmt.Errorf("decode Agent Run observation: %w", err)
	}
	return obs, nil
}

func (t *target) exchange(ctx context.Context, method, id string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, t.url+id, body)
	if err != nil {
		return nil, fmt.Errorf("construct Worker Run request: %w", err)
	}
	req.Header.Set(wire.PodHeader, t.uid)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := t.conn.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("contact Agent Run Worker: %w", err)
	}
	return resp, nil
}
