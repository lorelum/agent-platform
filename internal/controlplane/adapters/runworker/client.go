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
	"net/url"
	"strconv"
	"strings"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

type workerStore interface {
	GetContainer(context.Context, string) (environment.Container, error)
}

type workerCluster interface {
	AgentRunEndpoint(context.Context, string, environment.K8sRefs, string) (string, string, http.RoundTripper, error)
	AgentRunVolumeUID(context.Context, string, environment.K8sRefs) (string, error)
	AgentRunPods(context.Context, string, environment.K8sRefs) (environment.ResidentObservation, error)
}

type Workers struct {
	store   workerStore
	cluster workerCluster
}

func New(store workerStore, cluster workerCluster) *Workers {
	return &Workers{store: store, cluster: cluster}
}

const capabilityProbeID = "00000000-0000-0000-0000-000000000000"

// AvailableManagedMCP discovers only tool identities through the same authenticated
// Worker and Pod binding used for Start. It never invokes an MCP tool.
func (w *Workers) AvailableManagedMCP(ctx context.Context, scope agentrun.Scope) ([]wire.MCPToolRef, error) {
	return w.managedMCP(ctx, scope, http.MethodGet, nil)
}

// DiscoverManagedMCP requests publication evidence only for selected allow refs.
func (w *Workers) DiscoverManagedMCP(ctx context.Context, scope agentrun.Scope, refs []wire.MCPToolRef) ([]wire.MCPToolRef, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if !wire.ValidMCPTools(refs) {
		return nil, apperr.ErrInvalid
	}
	for _, ref := range refs {
		if ref.Policy != "allow" {
			return nil, apperr.ErrInvalid
		}
	}
	body, err := json.Marshal(refs)
	if err != nil {
		return nil, fmt.Errorf("encode managed MCP discovery selection: %w", err)
	}
	return w.managedMCP(ctx, scope, http.MethodPost, bytes.NewReader(body))
}

func (w *Workers) managedMCP(ctx context.Context, scope agentrun.Scope, method string, body io.Reader) ([]wire.MCPToolRef, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	t, err := w.target(ctx, agentrun.Job{Run: agentrun.Run{WorkerID: scope.WorkerID}, Owner: scope.Owner, PodUID: scope.PodUID})
	if err != nil {
		return nil, err
	}
	resp, err := t.exchange(ctx, method, capabilityProbeID+"/mcp-tools", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discover managed MCP tools: HTTP %d: %w", resp.StatusCode, agentrun.ErrUnavailable)
	}
	var refs []wire.MCPToolRef
	dec := json.NewDecoder(io.LimitReader(resp.Body, 16<<10))
	if err := dec.Decode(&refs); err != nil {
		return nil, fmt.Errorf("read managed MCP inventory: %w", err)
	}
	if !wire.ValidMCPTools(refs) {
		return nil, fmt.Errorf("invalid managed MCP inventory: %w", apperr.ErrInvalid)
	}
	return refs, nil
}

func (w *Workers) ConversationCapabilities(ctx context.Context, scope agentrun.Scope) (agentrun.RunCapabilities, error) {
	// HEAD uses a syntactically valid Run ID without creating a claim.
	t, err := w.target(ctx, agentrun.Job{Run: agentrun.Run{WorkerID: scope.WorkerID}, Owner: scope.Owner, PodUID: scope.PodUID})
	if err != nil {
		return agentrun.RunCapabilities{}, err
	}
	if err := t.probe(ctx, capabilityProbeID, true); err != nil {
		return agentrun.RunCapabilities{}, err
	}
	return t.capabilities, nil
}

func (w *Workers) Target(ctx context.Context, job agentrun.Job) (agentrun.Target, error) {
	return w.target(ctx, job)
}

func (w *Workers) target(ctx context.Context, job agentrun.Job) (*target, error) {
	worker, err := w.store.GetContainer(ctx, job.WorkerID)
	if err != nil {
		if errors.Is(err, apperr.ErrNotFound) {
			if job.PodUID != "" {
				return nil, agentrun.ErrPodReplaced
			}
			if job.VolumeUID != "" {
				return nil, fmt.Errorf("original Worker was deleted: %w", agentrun.ErrArtifactUnavailable)
			}
		}
		return nil, err
	}
	if worker.OwnerUserID != job.Owner {
		return nil, apperr.ErrNotFound
	}
	refs, err := environment.ParseK8sRefs(worker.K8sRefsJSON)
	if err != nil || refs.Combination == nil {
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
	if job.Status == agentrun.Dispatching {
		t.revision, t.contentID = job.Revision, job.ContentID
	}
	if job.Status == agentrun.Accepted || (job.PodUID == "" && job.VolumeUID != "") {
		// Probe the actual combined bridge and OMP asset, not the configured tag.
		if err := t.probe(ctx, job.RunID, false); err != nil {
			return nil, err
		}
		if t.capabilities.Report {
			t.volumeUID, err = w.cluster.AgentRunVolumeUID(ctx, worker.ID, refs)
			if err != nil {
				return nil, err
			}
		}
	}
	return t, nil
}

type target struct {
	uid, url     string
	volumeUID    string
	conn         http.RoundTripper
	revision     int64
	contentID    string
	capabilities agentrun.RunCapabilities
}

func (t *target) PodUID() string { return t.uid }

func (t *target) ReportVolumeUID() string { return t.volumeUID }

func (t *target) SupportsRunCommands() bool { return t.capabilities.Commands }

func (t *target) SupportsRunCommandsV2() bool { return t.capabilities.CommandsV2 }

func (t *target) CustomRuntimeVersion() string { return t.capabilities.CustomRuntimeVersion }

func (t *target) SupportsThinkingLevel() bool { return t.capabilities.ThinkingLevel }

func (t *target) SupportsPolicyOverrides() bool { return t.capabilities.PolicyOverrides }

func (t *target) SupportsSkillDirs() bool { return t.capabilities.SkillDirs }

func (t *target) probe(ctx context.Context, id string, interactive bool) error {
	resp, err := t.exchange(ctx, http.MethodHead, id, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || interactive && resp.Header.Get("X-AP-Agent-Conversations") != "1" {
		return fmt.Errorf("probe Agent Run Worker HTTP status %d: %w", resp.StatusCode, agentrun.ErrUnavailable)
	}
	t.capabilities = agentrun.RunCapabilities{
		Report:               resp.Header.Get(wire.ReportCapability) == "1",
		Commands:             resp.Header.Get(wire.RunCommandsCapability) == "1",
		CommandsV2:           resp.Header.Get(wire.RunCommandsV2Capability) == "1",
		ThinkingLevel:        resp.Header.Get(wire.ThinkingLevelCapability) == "1",
		PolicyOverrides:      resp.Header.Get(wire.PolicyOverridesCapability) == "1",
		SkillDirs:            resp.Header.Get(wire.SkillDirsCapability) == "1",
		CustomRuntimeVersion: resp.Header.Get(wire.CustomRuntimeCapability),
		CustomMCPConfigured:  resp.Header.Get(wire.CustomMCPCapability) == "1",
	}
	return nil
}

func (t *target) reportResponse(ctx context.Context, path string, q wire.ArtifactQuery) (io.ReadCloser, error) {
	query := url.Values{"conversationId": {q.ConversationID}, "volumeUid": {q.VolumeUID}}
	resp, err := t.exchange(ctx, http.MethodGet, path+"?"+query.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("read report from Worker: %w", agentrun.ErrUnavailable)
	}
	if resp.StatusCode == http.StatusOK {
		return resp.Body, nil
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone || resp.StatusCode == http.StatusConflict {
		return nil, agentrun.ErrArtifactUnavailable
	}
	return nil, agentrun.ErrUnavailable
}

func (t *target) Artifacts(ctx context.Context, id string, q wire.ArtifactQuery) ([]wire.Artifact, error) {
	body, err := t.reportResponse(ctx, id+"/artifacts", q)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var artifacts []wire.Artifact
	if err := json.NewDecoder(io.LimitReader(body, 32<<10)).Decode(&artifacts); err != nil {
		return nil, fmt.Errorf("decode Worker artifact index: %w", agentrun.ErrArtifactUnavailable)
	}
	return artifacts, nil
}

func (t *target) Artifact(ctx context.Context, id, artifactID string, q wire.ArtifactQuery) ([]byte, error) {
	body, err := t.reportResponse(ctx, id+"/artifacts/"+artifactID, q)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	contents, err := io.ReadAll(io.LimitReader(body, wire.MaxArtifactSize+1))
	if err != nil {
		return nil, fmt.Errorf("read Worker artifact: %w", agentrun.ErrUnavailable)
	}
	return contents, nil
}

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
	return t.request(ctx, http.MethodGet, id+"?after="+strconv.FormatInt(after, 10)+"&delta=1", nil)
}

func (t *target) ObserveEventsWait(ctx context.Context, id string, after int64, wait time.Duration) (wire.Observation, error) {
	path := id + "?after=" + strconv.FormatInt(after, 10) + "&delta=1"
	if ms := wait.Milliseconds(); ms > 0 {
		path += "&waitMs=" + strconv.FormatInt(ms, 10)
	}
	return t.request(ctx, http.MethodGet, path, nil)
}

func (t *target) Control(ctx context.Context, id string, control wire.Control) error {
	body, err := json.Marshal(control)
	if err != nil {
		return fmt.Errorf("encode Run control: %w", err)
	}
	resp, err := t.exchange(ctx, http.MethodPost, id+"/control", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("Worker control acceptance not proven: %w", errors.Join(apperr.ErrConflict, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("Worker control HTTP status %d: %w", resp.StatusCode, apperr.ErrConflict)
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
	if method == http.MethodGet && resp.StatusCode == http.StatusNotFound {
		return obs, agentrun.ErrUnclaimed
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
	if err := json.NewDecoder(io.LimitReader(resp.Body, wire.MaxReport*6+wire.EventPageBytes+(16<<10))).Decode(&obs); err != nil {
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
	if method == http.MethodPost && body != nil && t.revision > 0 && t.contentID != "" && strings.HasSuffix(id, "/control") {
		req.Header.Set(wire.ControlRevisionHeader, strconv.FormatInt(t.revision, 10))
		req.Header.Set(wire.ControlContentHeader, t.contentID)
	}
	resp, err := t.conn.RoundTrip(req)
	if err != nil {
		return nil, fmt.Errorf("contact Agent Run Worker: %w", err)
	}
	return resp, nil
}
