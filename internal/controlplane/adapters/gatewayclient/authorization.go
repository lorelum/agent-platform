package gatewayclient

import (
	"context"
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

type authorizationResponse struct {
	ExecutionID string `json:"executionId"`
	InstanceID  string `json:"instanceId"`
	Revoked     bool   `json:"revoked,omitempty"`
}

// ExecutionInstance 只读 GET /admin/config 的实例 ID 响应头：不解析正文，不探测上游。
func (a *SandboxGatewayAdapter) ExecutionInstance(ctx context.Context) (string, error) {
	resp, err := a.client.adminRequest(ctx, http.MethodGet, "/admin/config", nil)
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

func decodeAuthorization(resp *http.Response, id string, revoked bool) (string, error) {
	op := "register execution"
	if revoked {
		op = "revoke execution"
	}
	out, err := decodeJSONResponse[authorizationResponse](resp, op)
	if err != nil {
		return "", err
	}
	if out.ExecutionID != id || out.InstanceID == "" || out.Revoked != revoked {
		return "", fmt.Errorf("%s: invalid authorization response", op)
	}
	return out.InstanceID, nil
}
