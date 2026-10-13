package gatewayclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"
)

const upstreamReadTimeout = 20 * time.Second

// UpstreamsView.ActiveAlias 是单个协议槽的生效组（/admin/upstreams = responses）。
type UpstreamsView struct {
	Groups      []UpstreamGroupView `json:"groups"`
	ActiveAlias *string             `json:"activeAlias"`
}
type UpstreamModel struct {
	ID string `json:"id"`
}
type UpstreamModelList struct {
	Models []UpstreamModel `json:"models"`
}

func (c *HTTPClient) ListUpstreams(ctx context.Context) (UpstreamsView, error) {
	return c.listUpstreams(ctx, "/admin/upstreams")
}

// ListProtocolUpstreams 读 /admin/protocols/{protocol}/upstreams（ADR 0021）；旧网关 404
// 映射为 gateway_capability_unsupported（upstreamRead 既有规则），不回落 /admin/upstreams。
func (c *HTTPClient) ListProtocolUpstreams(ctx context.Context, protocol string) (UpstreamsView, error) {
	base, err := protocolPath(protocol)
	if err != nil {
		return UpstreamsView{}, err
	}
	return c.listUpstreams(ctx, base+"/upstreams")
}

func (c *HTTPClient) listUpstreams(ctx context.Context, op string) (UpstreamsView, error) {
	var view UpstreamsView
	raw, err := c.upstreamRead(ctx, op, "")
	if err != nil {
		return view, err
	}
	if err := decodeLimited(bytes.NewReader(raw), &view); err != nil {
		return view, readProtocolError(op)
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if view.Groups == nil || fields["activeAlias"] == nil {
		return UpstreamsView{}, readProtocolError(op)
	}
	for _, g := range view.Groups {
		if g.Alias == "" || g.BaseURL == "" || g.KeyFingerprint == "" {
			return UpstreamsView{}, readProtocolError(op)
		}
	}
	return view, nil
}

// FetchUpstreamModels 读 /admin/upstream-models。protocol 必须是三协议之一（本地校验，不触达网关）；
// alias 为空即该协议的默认槽。
func (c *HTTPClient) FetchUpstreamModels(ctx context.Context, alias, protocol string) (UpstreamModelList, error) {
	op := "/admin/upstream-models"
	if !validProtocol(protocol) || (alias != "" && !validAlias(alias)) {
		return UpstreamModelList{}, &Error{Operation: op, Status: 400, Code: "invalid_argument"}
	}
	query := url.Values{"protocol": {protocol}}
	if alias != "" {
		query.Set("alias", alias)
	}
	raw, err := c.upstreamRead(ctx, op, query.Encode())
	if err != nil {
		return UpstreamModelList{}, err
	}
	var view UpstreamModelList
	if decodeLimited(bytes.NewReader(raw), &view) != nil || len(view.Models) == 0 {
		return UpstreamModelList{}, readProtocolError(op)
	}
	for _, m := range view.Models {
		if m.ID == "" {
			return UpstreamModelList{}, readProtocolError(op)
		}
	}
	return view, nil
}

func validProtocol(protocol string) bool {
	switch protocol {
	case "responses", "chat", "messages":
		return true
	}
	return false
}
func readProtocolError(op string) error {
	return &Error{Operation: op, Status: 502, Err: errors.New("gateway read protocol mismatch")}
}

// Only these two reads have a 20s budget. Clone rather than mutate the injected
// client (often shared): its older 15s Timeout must not truncate the new budget.
// Keep its transport/TLS settings, but do not redirect an admin Bearer token.
func (c *HTTPClient) upstreamRead(ctx context.Context, op, query string) ([]byte, error) {
	if !c.configured {
		return nil, &Error{Operation: op, Status: 503, Err: ErrNotConfigured}
	}
	ctx, cancel := context.WithTimeout(ctx, upstreamReadTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, &Error{Operation: op, Status: 504, Err: context.Canceled}
	}
	req, err := c.newRequest(ctx, c.adminURL, http.MethodGet, op, nil, true)
	if err != nil {
		return nil, readProtocolError(op)
	}
	req.URL.RawQuery = query
	req.Header.Set("Accept", "application/json")
	hc := *c.http
	hc.Timeout = upstreamReadTimeout
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		status := 502
		if ctx.Err() != nil || IsNetTimeout(err) {
			status = 504
		}
		return nil, &Error{Operation: op, Status: status, Err: errors.New("gateway read request failed")}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil || IsNetTimeout(err) {
			return nil, &Error{Operation: op, Status: 504, Err: errors.New("gateway read timed out")}
		}
		return nil, readProtocolError(op)
	}
	if len(raw) > maxResponseBytes {
		return nil, readProtocolError(op)
	}
	if resp.StatusCode == 200 {
		return raw, nil
	}
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if decodeLimited(bytes.NewReader(raw), &payload) != nil || payload.Message == "" {
		return nil, readProtocolError(op)
	}
	status := resp.StatusCode
	code := payload.Code
	valid := false
	switch status {
	case 400:
		valid = op == "/admin/upstream-models" && code == "invalid_argument"
	case 404:
		if code == "not_found" {
			return nil, &Error{Operation: op, Status: 502, Remote: 404, Code: "gateway_capability_unsupported"}
		}
		valid = op == "/admin/upstream-models" && code == "upstream_alias_not_found"
	case 401:
		valid = code == "unauthorized"
		status = 502
	case 503:
		valid = code == "upstream_not_configured" || code == "upstream_config_unavailable"
	case 504:
		valid = code == "upstream_config_timeout" || op == "/admin/upstream-models" && code == "upstream_timeout"
	case 502:
		valid = op == "/admin/upstream-models" && (code == "upstream_config_invalid" || code == "upstream_auth_failed" || code == "upstream_endpoint_unsupported" || code == "upstream_unreachable")
	}
	if !valid {
		return nil, readProtocolError(op)
	}
	// Do not retain remote message or raw error chains in the read path.
	return nil, &Error{Operation: op, Status: status, Remote: resp.StatusCode, Code: code}
}
