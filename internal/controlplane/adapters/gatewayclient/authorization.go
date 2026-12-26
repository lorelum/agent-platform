package gatewayclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

type authorizationRequest struct {
	TokenSHA256   string    `json:"tokenSha256"`
	Protocols     []string  `json:"protocols"`
	Models        []string  `json:"models"`
	MaxRequests   int       `json:"maxRequests"`
	MaxConcurrent int       `json:"maxConcurrent"`
	ExpiresAt     time.Time `json:"expiresAt"`
}

func authorizationPath(id string) string {
	return "/admin/executions/" + url.PathEscape(id) + "/authorization"
}

type ExecutionRegistration struct {
	ExecutionID string `json:"executionId"`
	InstanceID  string `json:"instanceId"`
	Revoked     bool   `json:"revoked,omitempty"`
}

// ExecutionInstance 只读 GET /admin/config 的实例 ID 响应头：不解析正文，不探测上游。
func (c *HTTPClient) ExecutionInstance(ctx context.Context) (string, error) {
	resp, err := c.adminRequest(ctx, http.MethodGet, "/admin/config", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes)); err != nil {
		return "", badResponse("execution instance", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", remoteStatus("execution instance", resp.StatusCode)
	}
	instance := resp.Header.Get("X-Gateway-Instance-Id")
	if instance == "" {
		return "", &Error{Operation: "execution instance", Status: http.StatusBadGateway, Code: "instance_missing", Err: errors.New("gateway execution instance missing")}
	}
	return instance, nil
}

func (c *HTTPClient) registerExecution(ctx context.Context, id string, in authorizationRequest) (string, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return "", fmt.Errorf("encode execution authorization: %w", err)
	}
	resp, err := c.adminRequest(ctx, http.MethodPut, authorizationPath(id), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	return decodeRegistration(resp, id)
}

func decodeRegistration(resp *http.Response, id string) (string, error) {
	out, err := decodeJSONResponse[ExecutionRegistration](resp, "register execution")
	if err != nil {
		return "", err
	}
	if out.ExecutionID != id || out.InstanceID == "" || out.Revoked {
		return "", fmt.Errorf("invalid execution registration response")
	}
	return out.InstanceID, nil
}

func (c *HTTPClient) RevokeExecution(ctx context.Context, id string) error {
	resp, err := c.adminRequest(ctx, http.MethodDelete, authorizationPath(id), nil)
	if err != nil {
		return err
	}
	out, err := decodeJSONResponse[ExecutionRegistration](resp, "revoke execution")
	if err != nil {
		return err
	}
	if out.ExecutionID != id || out.InstanceID == "" || !out.Revoked {
		return fmt.Errorf("invalid execution revocation response")
	}
	return nil
}
