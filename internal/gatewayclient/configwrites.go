package gatewayclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const configWriteTimeout = 20 * time.Second

func validConfirmation(v *Confirmation) bool {
	return v != nil && v.Semantics == "persist-first" && strings.TrimSpace(v.ResourceVersion) != ""
}

// Write confirmation is stronger than GET capability detection: all fields are
// captured from the confirmed publication, including its synced source version.
func validWriteConfig(v ConfigView) bool {
	if !validConfirmation(v.Confirmation) || v.Generation == 0 || v.LoadedAt.IsZero() ||
		!v.APIKey.Configured || v.APIKey.Fingerprint == nil || strings.TrimSpace(*v.APIKey.Fingerprint) == "" ||
		v.Persistence.Status != "synced" || v.Persistence.ResourceVersion == nil ||
		*v.Persistence.ResourceVersion != v.Confirmation.ResourceVersion {
		return false
	}
	u, err := url.Parse(v.UpstreamBaseURL)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.Hostname() != "" &&
		u.User == nil && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && !u.ForceQuery &&
		u.Fragment == "" && !strings.Contains(v.UpstreamBaseURL, "#")
}

// One end-to-end budget includes capability detection. Clone the client so its
// legacy 15s timeout cannot truncate writes, without mutating a shared client.
// probePath 是同一槽的 GET 端点；404 = 网关不提供该端点（旧网关），写请求绝不发出。
func (c *HTTPClient) writeConfig(ctx context.Context, probePath, method, path string, body io.Reader) (ConfigView, error) {
	ctx, cancel := context.WithTimeout(ctx, configWriteTimeout)
	defer cancel()
	hc := *c.http
	hc.Timeout = configWriteTimeout
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client := *c
	client.http = &hc
	probe, err := client.adminRequest(ctx, http.MethodGet, probePath, nil)
	if err != nil {
		return ConfigView{}, err
	}
	if probe.StatusCode == http.StatusNotFound {
		probe.Body.Close()
		return ConfigView{}, capabilityUnsupported(path)
	}
	probeStatus := probe.StatusCode
	view, err := decodeJSONResponse[ConfigView](probe, probePath)
	if err != nil && probeStatus != http.StatusOK {
		return ConfigView{}, err
	}
	if err != nil || !validConfirmation(view.Confirmation) {
		return ConfigView{}, capabilityUnsupported(path)
	}
	resp, err := client.adminRequest(ctx, method, path, body)
	if err != nil {
		return ConfigView{}, &Error{Operation: path, Status: 504, Code: "config_write_unknown", Err: errors.New("configuration write result is unknown")}
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
		var payload struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if readErr == nil && len(raw) <= maxResponseBytes && json.Unmarshal(raw, &payload) == nil {
			valid := resp.StatusCode == 503 && (payload.Code == "config_write_rejected" || payload.Code == "config_publish_failed") || resp.StatusCode == 504 && (payload.Code == "config_write_unknown" || payload.Code == "config_apply_timeout")
			if valid {
				return ConfigView{}, &Error{Operation: path, Status: resp.StatusCode, Remote: resp.StatusCode, Code: payload.Code}
			}
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return ConfigView{}, unknownWrite(path)
		}
		e := remoteStatus(path, resp.StatusCode)
		if ge, ok := e.(*Error); ok {
			ge.Detail = remoteStatusDetail(resp.StatusCode, strings.NewReader(string(raw)))
		}
		return ConfigView{}, e
	}
	view, err = decodeJSONResponse[ConfigView](resp, path)
	if err != nil || !validWriteConfig(view) {
		return ConfigView{}, unknownWrite(path)
	}
	return view, nil
}

func unknownWrite(path string) error {
	return &Error{Operation: path, Status: 504, Code: "config_write_unknown", Err: errors.New("configuration write confirmation is invalid or unavailable")}
}

func capabilityUnsupported(op string) error {
	return &Error{Operation: op, Status: 503, Code: "gateway_capability_unsupported"}
}
