package paseocentral

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/lorelum/agent-platform/internal/native/codex"
)

var (
	containerLabel = regexp.MustCompile(`^ctr-[0-9a-f]{12}$`)
	domainSuffix   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
)

// CatalogClient derives the logical Host URL from the existing Paseo suffix.
// readPassword reads the instance's owned password Secret on demand.
type CatalogClient struct {
	suffix       string
	readPassword func(context.Context, string) (string, error)
	httpClient   *http.Client
}

func NewCatalogClient(suffix string, readPassword func(context.Context, string) (string, error)) *CatalogClient {
	return &CatalogClient{
		suffix: suffix, readPassword: readPassword,
		httpClient: &http.Client{CheckRedirect: noRedirect},
	}
}

func noRedirect(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

func (c *CatalogClient) ActivateCatalog(ctx context.Context, containerID, serverID string, modelIDs []string, current func(context.Context) bool, result *codex.CatalogActivation) {
	ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	conn, outcome := c.connect(ctx, containerID, serverID)
	if outcome.Status != "succeeded" {
		result.Discovery = outcome
		return
	}
	defer conn.ws.CloseNow()
	codex.ActivateCentralCatalog(ctx, conn, modelIDs, current, result)
}

func (c *CatalogClient) connect(ctx context.Context, containerID, serverID string) (*catalogSession, codex.ActivationOutcome) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if !containerLabel.MatchString(containerID) || !domainSuffix.MatchString(c.suffix) || serverID == "" || c.readPassword == nil {
		return nil, failed("invalid-central-target")
	}
	password, err := c.readPassword(ctx, containerID)
	if err != nil || password == "" {
		return nil, failed("paseo-password-unavailable")
	}
	endpoint := url.URL{Scheme: "wss", Host: containerID + "." + c.suffix, Path: "/ws"}
	ws, _, err := websocket.Dial(ctx, endpoint.String(), &websocket.DialOptions{HTTPClient: c.httpClient})
	if err != nil {
		return nil, failed("central-unavailable")
	}
	ws.SetReadLimit(8 * 1024 * 1024)
	if outcome := confirmHost(ctx, ws, serverID, password); outcome.Status != "succeeded" {
		_ = ws.CloseNow()
		return nil, outcome
	}
	return &catalogSession{ws: ws}, succeeded()
}

func confirmHost(ctx context.Context, ws *websocket.Conn, serverID, password string) codex.ActivationOutcome {
	// A fresh client ID keeps this operation out of any retained SDK session.
	hello := map[string]any{
		"type": "hello", "clientId": "ap-catalog-" + rand.Text(), "clientType": "cli", "protocolVersion": 1,
		"sessionPermissions": []string{"daemon.read", "workspace.read", "workspace.write"},
		"auth":               map[string]string{"kind": "password", "password": password},
		"capabilities":       map[string]bool{"hello_rejection": true, "explicit_event_subscriptions": true, "all_providers": true, "background_agents": true},
	}
	if err := wsjson.Write(ctx, ws, hello); err != nil {
		return failed("central-handshake-unconfirmed")
	}
	for {
		frame, err := readFrame(ctx, ws)
		if err != nil {
			return failed("central-handshake-unconfirmed")
		}
		if frame.Type == "hello.rejected" {
			return failed("central-hello-rejected")
		}
		if frame.Type != "session" || frame.Message.Type != "status" {
			continue
		}
		var info struct {
			Status          string `json:"status"`
			ServerID        string `json:"serverId"`
			ProtocolVersion int    `json:"protocolVersion"`
			Features        struct {
				NonAgentMessageQueue bool `json:"nonAgentMessageQueue"`
				HostMultiplexing     bool `json:"hostMultiplexing"`
			} `json:"features"`
		}
		if json.Unmarshal(frame.Message.Payload, &info) != nil {
			return failed("invalid-server-info")
		}
		if info.Status != "server_info" {
			continue
		}
		if info.ServerID != serverID {
			return failed("server-id-mismatch")
		}
		// The standalone route can advertise the same original ID. Its host
		// multiplexing flag distinguishes it from the logical Worker Host.
		if info.ProtocolVersion != 1 || !info.Features.NonAgentMessageQueue || info.Features.HostMultiplexing {
			return failed("not-central-worker-host")
		}
		return succeeded()
	}
}

type envelope struct {
	Type    string `json:"type"`
	Message struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	} `json:"message"`
}

func readFrame(ctx context.Context, ws *websocket.Conn) (envelope, error) {
	var frame envelope
	kind, data, err := ws.Read(ctx)
	if err != nil {
		return frame, err
	}
	if kind != websocket.MessageText {
		return frame, fmt.Errorf("expected Paseo text frame")
	}
	err = json.Unmarshal(data, &frame)
	return frame, err
}

type catalogSession struct {
	ws          *websocket.Conn
	requestSeq  int
	unconfirmed bool
}

type request struct {
	Type              string     `json:"type"`
	RequestID         string     `json:"requestId"`
	CWD               string     `json:"cwd,omitempty"`
	Provider          string     `json:"provider,omitempty"`
	Providers         []string   `json:"providers,omitempty"`
	AgentID           string     `json:"agentId,omitempty"`
	IncludeBackground *bool      `json:"includeBackground,omitempty"`
	Filter            *filter    `json:"filter,omitempty"`
	Sort              []sortTerm `json:"sort,omitempty"`
	Page              *page      `json:"page,omitempty"`
}

type filter struct {
	IncludeArchived   bool `json:"includeArchived"`
	IncludeBackground bool `json:"includeBackground"`
}

type sortTerm struct {
	Key       string `json:"key"`
	Direction string `json:"direction"`
}

type page struct {
	Limit  int    `json:"limit"`
	Cursor string `json:"cursor,omitempty"`
}

func (c *catalogSession) call(ctx context.Context, msg request, want string, dst any) codex.ActivationOutcome {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if ctx.Err() != nil || c.unconfirmed {
		return codex.ActivationOutcome{Status: "skipped", Reason: "central-request-not-sent"}
	}
	c.requestSeq++
	msg.RequestID = strconv.Itoa(c.requestSeq)
	if err := wsjson.Write(ctx, c.ws, struct {
		Type    string  `json:"type"`
		Message request `json:"message"`
	}{"session", msg}); err != nil {
		return c.loseConnection()
	}
	for {
		frame, err := readFrame(ctx, c.ws)
		if err != nil {
			return c.loseConnection()
		}
		if frame.Type != "session" || frame.Message.Type != want && frame.Message.Type != "rpc_error" && frame.Message.Type != "status" {
			continue
		}
		var header struct {
			RequestID   string `json:"requestId"`
			RequestType string `json:"requestType"`
			Status      string `json:"status"`
			Error       string `json:"error"`
			Code        string `json:"code"`
		}
		if json.Unmarshal(frame.Message.Payload, &header) != nil || header.Status == "server_info" {
			return c.loseConnection()
		}
		if header.RequestID != msg.RequestID {
			continue
		}
		if frame.Message.Type == "rpc_error" && (header.RequestType == "" || header.RequestType == msg.Type) && header.Error != "" {
			return rejected(header.Code, header.Error)
		}
		if frame.Message.Type != want || want == "status" && header.Status != "agent_refreshed" || json.Unmarshal(frame.Message.Payload, dst) != nil {
			return c.loseConnection()
		}
		return succeeded()
	}
}

func (c *catalogSession) loseConnection() codex.ActivationOutcome {
	c.unconfirmed = true
	return codex.ActivationOutcome{Status: "unknown", Reason: "central-response-unconfirmed"}
}

func rejected(code, message string) codex.ActivationOutcome {
	if code == "agent_refresh_failed" {
		switch {
		case strings.HasPrefix(message, "Agent is busy or has pending work: "):
			return codex.ActivationOutcome{Status: "skipped", Reason: "busy-or-pending-work"}
		case strings.HasPrefix(message, "Agent is not registered and unarchived on this Worker Host: "):
			return codex.ActivationOutcome{Status: "skipped", Reason: "archived-or-no-longer-registered"}
		case strings.HasPrefix(message, "Agent is not a live, persisted Codex agent on this Worker Host: "), strings.HasPrefix(message, "Codex runtime is not confirmed idle: "):
			return codex.ActivationOutcome{Status: "skipped", Reason: "runtime-ineligible"}
		}
	}
	return failed("central-request-rejected")
}

func succeeded() codex.ActivationOutcome { return codex.ActivationOutcome{Status: "succeeded"} }
func failed(reason string) codex.ActivationOutcome {
	return codex.ActivationOutcome{Status: "failed", Reason: reason}
}

func (c *catalogSession) FetchAgents(ctx context.Context, cursor string) ([]codex.CentralCatalogAgent, string, codex.ActivationOutcome) {
	var payload struct {
		Entries []struct {
			codex.CentralCatalogAgent `json:"agent"`
		} `json:"entries"`
		PageInfo *struct {
			NextCursor string `json:"nextCursor"`
			HasMore    *bool  `json:"hasMore"`
		} `json:"pageInfo"`
	}
	includeBackground := false
	outcome := c.call(ctx, request{
		Type: "fetch_agents_request", IncludeBackground: &includeBackground, Filter: &filter{},
		Sort: []sortTerm{{Key: "created_at", Direction: "desc"}}, Page: &page{Limit: 200, Cursor: cursor},
	}, "fetch_agents_response", &payload)
	if outcome.Status != "succeeded" {
		return nil, "", outcome
	}
	p := payload.PageInfo
	if payload.Entries == nil || p == nil || p.HasMore == nil || *p.HasMore != (p.NextCursor != "") {
		return nil, "", failed("incomplete-agent-directory")
	}
	agents := make([]codex.CentralCatalogAgent, 0, len(payload.Entries))
	for _, entry := range payload.Entries {
		if entry.ID == "" || entry.CWD == "" || entry.Provider == "" {
			return nil, "", failed("invalid-agent-evidence")
		}
		agents = append(agents, entry.CentralCatalogAgent)
	}
	return agents, p.NextCursor, outcome
}

func (c *catalogSession) FetchAgent(ctx context.Context, id string) (*codex.CentralCatalogAgent, codex.ActivationOutcome) {
	var payload struct {
		Agent *codex.CentralCatalogAgent `json:"agent"`
		Error string                     `json:"error"`
	}
	outcome := c.call(ctx, request{Type: "fetch_agent_request", AgentID: id}, "fetch_agent_response", &payload)
	if outcome.Status == "succeeded" && payload.Error != "" {
		return nil, failed("agent-lookup-rejected")
	}
	return payload.Agent, outcome
}

func (c *catalogSession) RefreshDirectory(ctx context.Context, cwd string) codex.ActivationOutcome {
	var payload struct {
		Acknowledged *bool `json:"acknowledged"`
	}
	outcome := c.call(ctx, request{Type: "refresh_providers_snapshot_request", CWD: cwd, Providers: []string{codex.Framework}}, "refresh_providers_snapshot_response", &payload)
	if outcome.Status == "succeeded" {
		if payload.Acknowledged == nil {
			return c.loseConnection()
		}
		if !*payload.Acknowledged {
			return failed("directory-refresh-rejected")
		}
	}
	return outcome
}

func (c *catalogSession) ListModels(ctx context.Context, cwd string) ([]string, codex.ActivationOutcome) {
	var payload struct {
		Provider string `json:"provider"`
		Models   []struct {
			ID string `json:"id"`
		} `json:"models"`
		Error string `json:"error"`
	}
	outcome := c.call(ctx, request{Type: "list_provider_models_request", CWD: cwd, Provider: codex.Framework}, "list_provider_models_response", &payload)
	if outcome.Status != "succeeded" {
		return nil, outcome
	}
	if payload.Provider != codex.Framework || payload.Error != "" || payload.Models == nil {
		return nil, failed("model-list-unconfirmed")
	}
	ids := make([]string, 0, len(payload.Models))
	for _, model := range payload.Models {
		ids = append(ids, model.ID)
	}
	return ids, outcome
}

func (c *catalogSession) RefreshAgent(ctx context.Context, id string) codex.ActivationOutcome {
	var payload struct {
		AgentID      string `json:"agentId"`
		TimelineSize *int   `json:"timelineSize"`
	}
	outcome := c.call(ctx, request{Type: "refresh_agent_request", AgentID: id}, "status", &payload)
	if outcome.Status == "succeeded" && (payload.AgentID != id || payload.TimelineSize == nil || *payload.TimelineSize < 0) {
		return c.loseConnection()
	}
	return outcome
}
