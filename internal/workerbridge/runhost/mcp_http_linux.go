//go:build linux

package runhost

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
	"github.com/lorelum/agent-platform/internal/workercontract/mcpprojection"
)

const (
	mcpProjection = "/etc/platform-mcp"
	mcpDescriptor = "/etc/codex-config/mcp-digest"
	mcpProtocol = customruntime.MCPProtocolVersion
	maxMCPResponse = 256 << 10
	maxMCPResult = 32 << 10
	mcpCloseTimeout = time.Second
)

var mcpDigestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var errMCPProtocol = errors.New("invalid MCP exchange")
var errMCPRemote = errors.New("MCP server rejected request")

func mcpReadBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readMCPBytes(f, limit)
}

func readMCPBytes(r io.Reader, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errMCPProtocol
	}
	return raw, nil
}

func activeMCPDigest(descriptor string) string {
	raw, err := mcpReadBounded(descriptor, 128)
	digest := strings.TrimSpace(string(raw))
	if err != nil || !mcpDigestPattern.MatchString(digest) {
		return ""
	}
	return digest
}

func projectedMCPSource(root, descriptor, id string) (mcpprojection.Source, string, string) {
	digest := activeMCPDigest(descriptor)
	if digest == "" {
		return mcpprojection.Source{}, "", wire.MCPSourceUnavailable
	}
	raw, err := mcpReadBounded(filepath.Join(root, digest+".json"), mcpprojection.MaxBytes)
	hash := sha256.Sum256(raw)
	var snapshot mcpprojection.Snapshot
	if err != nil || hex.EncodeToString(hash[:]) != digest || json.Unmarshal(raw, &snapshot) != nil || activeMCPDigest(descriptor) != digest {
		return mcpprojection.Source{}, "", wire.MCPSourceUnavailable
	}
	for _, source := range snapshot.Agents["omp"] {
		if source.ID != id || !source.Enabled {
			continue
		}
		if source.Transport != "http" {
			return mcpprojection.Source{}, "", wire.UnsupportedTransport
		}
		return source, digest, ""
	}
	return mcpprojection.Source{}, "", wire.MCPSourceUnavailable
}

type mcpHTTP struct {
	http *http.Client
	source mcpprojection.Source
	version, session string
	id int
	secrets []string
}

type mcpEnvelope struct {
	JSONRPC string `json:"jsonrpc"`
	ID json.RawMessage `json:"id"`
	Method string `json:"method"`
	Result json.RawMessage `json:"result"`
	Error *struct { Code *int `json:"code"`; Message *string `json:"message"` } `json:"error"`
}

func openMCP(ctx context.Context, source mcpprojection.Source) (client *mcpHTTP, _ error) {
	u, err := url.Parse(source.URL)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errMCPProtocol
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errMCPProtocol
	}
	// No implicit environment proxy, redirect, cookie jar, or external URL learned
	// from an SSE event. All requests target the same accepted endpoint.
	transport := &http.Transport{DisableKeepAlives: true}
	c := &mcpHTTP{source: source, http: &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	c.secrets = append(c.secrets, source.URL)
	for _, values := range query {
		c.secrets = append(c.secrets, values...)
	}
	for name, value := range source.Headers {
		switch strings.ToLower(name) {
		case "host", "connection", "content-length", "transfer-encoding", "expect", "upgrade", "trailer", "te", "proxy-authorization", "mcp-session-id", "mcp-protocol-version":
			return nil, errMCPProtocol
		}
		c.secrets = append(c.secrets, value)
		if strings.EqualFold(name, "authorization") {
			if _, credential, ok := strings.Cut(value, " "); ok {
				c.secrets = append(c.secrets, strings.TrimSpace(credential))
			}
		} else if strings.EqualFold(name, "cookie") {
			if cookies, err := http.ParseCookie(value); err == nil {
				for _, cookie := range cookies {
					c.secrets = append(c.secrets, cookie.Value)
				}
			}
		}
	}
	defer func() {
		if client == nil {
			c.close(ctx)
		}
	}()
	var initialized struct {
		Version string `json:"protocolVersion"`
		Capabilities struct { Tools *struct{} `json:"tools"` } `json:"capabilities"`
	}
	if err := c.exchange(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocol, "capabilities": struct{}{},
		"clientInfo": map[string]string{"name": "agent-platform", "version": "1"},
	}, &initialized); err != nil {
		return nil, err
	}
	if initialized.Capabilities.Tools == nil || (initialized.Version != mcpProtocol && initialized.Version != "2025-06-18" && initialized.Version != "2025-11-25") {
		return nil, errMCPProtocol
	}
	c.version = initialized.Version
	c.secrets = append(c.secrets, c.session)
	// Longest first so an entire header is removed before a contained value.
	slices.SortFunc(c.secrets, func(a, b string) int { return len(b) - len(a) })
	if err := c.exchange(ctx, "notifications/initialized", nil, nil); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *mcpHTTP) close(ctx context.Context) {
	defer c.http.CloseIdleConnections()
	if c.session == "" {
		return
	}
	// Cleanup still applies after cancellation or a failed exchange.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mcpCloseTimeout)
	defer cancel()
	if response, err := c.request(ctx, http.MethodDelete, nil); err == nil {
		// DELETE is best-effort, including servers that return 405.
		response.Body.Close()
	}
}

func (c *mcpHTTP) request(ctx context.Context, method string, body []byte) (*http.Response, error) {
	var payload io.Reader
	if body != nil {
		payload = bytes.NewReader(body)
	}
	r, err := http.NewRequestWithContext(ctx, method, c.source.URL, payload)
	if err != nil {
		return nil, errMCPProtocol
	}
	// Do not let net/http rewind a call even if a server supplied an
	// Idempotency-Key in the accepted headers or an HTTP stream is reset.
	r.GetBody = nil
	for name, value := range c.source.Headers {
		r.Header.Set(name, value)
	}
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
	}
	version := c.version
	if c.session != "" {
		r.Header.Set("Mcp-Session-Id", c.session)
		if version == "" {
			version = mcpProtocol
		}
	}
	if version != "" {
		r.Header.Set("MCP-Protocol-Version", version)
	}
	response, err := c.http.Do(r)
	if err != nil {
		return nil, errMCPProtocol
	}
	return response, nil
}

func (c *mcpHTTP) respondToPing(ctx context.Context, id json.RawMessage) error {
	body, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID json.RawMessage `json:"id"`
		Result struct{} `json:"result"`
	}{JSONRPC: "2.0", ID: id})
	if err != nil {
		return errMCPProtocol
	}
	response, err := c.request(ctx, http.MethodPost, body)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusAccepted {
		return errMCPProtocol
	}
	return nil
}

func (c *mcpHTTP) exchange(ctx context.Context, method string, params, result any) error {
	frame := struct {
		JSONRPC string `json:"jsonrpc"`
		Method string `json:"method"`
		ID int `json:"id,omitempty"`
		Params any `json:"params,omitempty"`
	}{JSONRPC: "2.0", Method: method, Params: params}
	if result != nil {
		c.id++
		frame.ID = c.id
	}
	body, err := json.Marshal(frame)
	if err != nil {
		return errMCPProtocol
	}
	response, err := c.request(ctx, http.MethodPost, body)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if result == nil {
		if response.StatusCode != http.StatusAccepted {
			return errMCPProtocol
		}
		return nil
	}
	if response.StatusCode != http.StatusOK {
		return errMCPProtocol
	}
	if method == "initialize" {
		session := response.Header.Get("Mcp-Session-Id")
		if len(session) > 1024 || strings.IndexFunc(session, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
			return errMCPProtocol
		}
		c.session = session
	}
	var reply mcpEnvelope
	id := strconv.Itoa(frame.ID)
	media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	switch media {
	case "application/json":
		raw, err := readMCPBytes(response.Body, maxMCPResponse)
		if err != nil || json.Unmarshal(raw, &reply) != nil {
			return errMCPProtocol
		}
	case "text/event-stream":
		var err error
		reply, err = c.readMCPSSE(ctx, response.Body, id)
		if err != nil {
			return err
		}
	default:
		return errMCPProtocol
	}
	if reply.JSONRPC != "2.0" || reply.Method != "" || string(reply.ID) != id {
		return errMCPProtocol
	}
	if reply.Error != nil && reply.Error.Code != nil && reply.Error.Message != nil && len(reply.Result) == 0 {
		return errMCPRemote
	}
	if reply.Error != nil || len(reply.Result) == 0 || reply.Result[0] != '{' || json.Unmarshal(reply.Result, result) != nil {
		return errMCPProtocol
	}
	return nil
}

func (c *mcpHTTP) readMCPSSE(ctx context.Context, r io.Reader, id string) (mcpEnvelope, error) {
	scanner := bufio.NewScanner(io.LimitReader(r, maxMCPResponse+1))
	scanner.Buffer(make([]byte, 4096), maxMCPResponse)
	var data bytes.Buffer
	var size int
	for scanner.Scan() {
		line := scanner.Bytes()
		size += len(line) + 1
		if size > maxMCPResponse {
			break
		}
		if len(line) == 0 {
			var reply mcpEnvelope
			if data.Len() > 0 && json.Unmarshal(data.Bytes(), &reply) == nil && reply.JSONRPC == "2.0" {
				switch reply.Method {
				case "ping":
					// A server request ID can collide with our pending request ID.
					if len(reply.ID) > 0 && (reply.ID[0] == '"' ||
						((reply.ID[0] == '-' || reply.ID[0] >= '0' && reply.ID[0] <= '9') && bytes.IndexAny(reply.ID, ".eE") < 0)) {
						if err := c.respondToPing(ctx, reply.ID); err != nil {
							return mcpEnvelope{}, err
						}
					}
				case "":
					if string(reply.ID) == id {
						return reply, nil
					}
				}
			}
			data.Reset()
		} else if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			payload, _ = bytes.CutPrefix(payload, []byte(" "))
			data.Write(payload)
			data.WriteByte('\n')
		}
	}
	return mcpEnvelope{}, errMCPProtocol
}

type remoteMCPTool struct {
	Name string `json:"name"`
	Description string `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

func (c *mcpHTTP) listMCPTools(ctx context.Context, names map[string]remoteMCPTool) error {
	params := map[string]string{}
	remaining := len(names)
	for range 16 {
		var result struct {
			Tools []remoteMCPTool `json:"tools"`
			Next string `json:"nextCursor"`
		}
		if err := c.exchange(ctx, "tools/list", params, &result); err != nil {
			return err
		}
		for _, tool := range result.Tools {
			prior, selected := names[tool.Name]
			if !selected {
				continue
			}
			if prior.Name != "" {
				return errMCPProtocol
			}
			names[tool.Name] = tool
			remaining--
		}
		if remaining == 0 {
			return nil
		}
		if result.Next == "" {
			return nil
		}
		if result.Next == params["cursor"] {
			break
		}
		params["cursor"] = result.Next
	}
	return errMCPProtocol
}

func (c *mcpHTTP) findTool(ctx context.Context, name string) error {
	names := map[string]remoteMCPTool{name: {}}
	if err := c.listMCPTools(ctx, names); err != nil || names[name].Name == "" {
		return errMCPProtocol
	}
	return nil
}

func (c *mcpHTTP) callTool(ctx context.Context, name string, arguments json.RawMessage) (string, string) {
	var result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
	}
	if err := c.exchange(ctx, "tools/call", map[string]any{"name": name, "arguments": arguments}, &result); err != nil {
		if errors.Is(err, errMCPRemote) {
			return "", wire.MCPCallFailed
		}
		return "", wire.MCPResultUnknown
	}
	if result.IsError {
		return "", wire.MCPCallFailed
	}
	if result.Content == nil {
		return "", wire.MCPResultUnknown
	}
	var text strings.Builder
	for _, part := range result.Content {
		if part.Type != "text" {
			continue
		}
		if text.Len() > 0 {
			text.WriteByte('\n')
		}
		text.WriteString(part.Text)
	}
	clean := text.String()
	if clean == "" && len(result.Structured) > 0 && result.Structured[0] == '{' {
		clean = string(result.Structured)
	}
	// Do not expose remote diagnostics or follow opaque content. Scrub
	// reflected configuration values from the data released to the Run.
	clean = strings.Map(func(r rune) rune {
		if (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, clean)
	clean = c.redactMCPSecrets(clean)
	if len(clean) > maxMCPResult {
		for i := maxMCPResult; i > 0; i-- {
			if clean[i]&0xc0 != 0x80 {
				clean = clean[:i] + "\n[result truncated]"
				break
			}
		}
	}
	if strings.TrimSpace(clean) == "" {
		clean = "[Tool returned no displayable text.]"
	}
	return clean, ""
}

func (c *mcpHTTP) redactMCPSecrets(clean string) string {
	var replacements []string
	for _, secret := range c.secrets {
		if secret == "" {
			continue
		}
		replacements = append(replacements, secret, "[redacted]")
		escaped, _ := json.Marshal(secret)
		if encoded := string(escaped[1:len(escaped)-1]); encoded != secret {
			replacements = append(replacements, encoded, "[redacted]")
		}
		if encoded := url.QueryEscape(secret); encoded != secret {
			replacements = append(replacements, encoded, "[redacted]")
		}
	}
	if len(replacements) != 0 {
		clean = strings.NewReplacer(replacements...).Replace(clean)
	}
	return clean
}
