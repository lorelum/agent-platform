package gatewayclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/sandbox"
	"io"
	"net/http"
)

var errSandboxGatewayRedirect = errors.New("sandbox gateway redirect refused")

// SandboxGatewayAdapter bridges HTTPClient to sandbox.GatewayAuthorizer using an
// isolated http.Client copy that refuses all 3xx redirects without altering Pi's client.
type SandboxGatewayAdapter struct {
	client *HTTPClient
}

// NewSandboxGatewayAdapter constructs a redirect-hardened sandbox GatewayAuthorizer.
func NewSandboxGatewayAdapter(client *HTTPClient) (*SandboxGatewayAdapter, error) {
	if client == nil {
		return nil, errors.New("sandbox gateway adapter requires a non-nil HTTPClient")
	}
	clientCopy := *client
	if client.http != nil {
		hcCopy := *client.http
		hcCopy.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errSandboxGatewayRedirect
		}
		clientCopy.http = &hcCopy
	}
	return &SandboxGatewayAdapter{client: &clientCopy}, nil
}

func (a *SandboxGatewayAdapter) ExecutionInstance(ctx context.Context) (string, error) {
	return a.client.ExecutionInstance(ctx)
}

// RegisterSandboxAuthorization sends a single-shot (GetBody == nil) PUT reusing
// gatewayclient's request and registration decoding. Only explicit rejections
// from an identified gateway rule out a pending registration.
func (a *SandboxGatewayAdapter) RegisterSandboxAuthorization(ctx context.Context, authID string, auth sandbox.GatewayAuthorization) sandbox.GatewayRegisterOutcome {
	if !a.client.configured {
		return sandbox.GatewayRegisterOutcome{
			Outcome: sandbox.OpRejected,
			Err:     &Error{Operation: "register sandbox execution", Status: http.StatusServiceUnavailable, Err: ErrNotConfigured},
		}
	}
	auth.ExpiresAt = auth.ExpiresAt.UTC()
	raw, err := json.Marshal(authorizationRequest(auth))
	if err != nil {
		return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpRejected, Err: fmt.Errorf("encode sandbox authorization: %w", err)}
	}

	reqPath := authorizationPath(authID)
	req, err := a.client.newRequest(ctx, http.MethodPut, reqPath, io.NopCloser(bytes.NewReader(raw)))
	if err != nil {
		return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpRejected, Err: err}
	}
	req.ContentLength = int64(len(raw))
	req.GetBody = nil

	resp, err := a.client.http.Do(req)
	if err != nil {
		status := http.StatusBadGateway
		if ctx.Err() != nil || isNetTimeout(err) {
			status = http.StatusGatewayTimeout
		}
		return sandbox.GatewayRegisterOutcome{
			Outcome: sandbox.OpUnknown,
			Err:     &Error{Operation: "register sandbox execution", Status: status, Err: err},
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return classifyRegisterRejection(resp)
	}
	instanceID, err := decodeRegistration(resp, authID)
	if err != nil {
		return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpUnknown, Err: err}
	}
	return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpSucceeded, InstanceID: instanceID}
}

func (a *SandboxGatewayAdapter) RevokeSandboxAuthorization(ctx context.Context, authID string) sandbox.GatewayRevokeOutcome {
	if err := a.client.RevokeExecution(ctx, authID); err != nil {
		return sandbox.GatewayRevokeOutcome{Outcome: sandbox.OpUnknown, Err: err}
	}
	return sandbox.GatewayRevokeOutcome{Outcome: sandbox.OpSucceeded}
}

func classifyRegisterRejection(resp *http.Response) sandbox.GatewayRegisterOutcome {
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))

	gwErr := remoteStatus("register sandbox execution", resp.StatusCode)
	if ids := resp.Header.Values("X-Gateway-Instance-Id"); readErr == nil && len(ids) == 1 && ids[0] != "" {
		var payload struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(body, &payload) == nil {
			if (resp.StatusCode == http.StatusBadRequest && payload.Code == "invalid_authorization") ||
				(resp.StatusCode == http.StatusUnauthorized && payload.Code == "unauthorized") ||
				(resp.StatusCode == http.StatusServiceUnavailable && payload.Code == "registry_full") {
				return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpRejected, CapacityExhausted: payload.Code == "registry_full", Err: gwErr}
			}
		}
	}
	return sandbox.GatewayRegisterOutcome{Outcome: sandbox.OpUnknown, Err: gwErr}
}
