package gatewayclient

import (
	"context"

	"github.com/lorelum/agent-platform/internal/controlplane/execution"
)

func (c *HTTPClient) RegisterExecution(ctx context.Context, id string, in execution.Authorization) (string, error) {
	return c.registerExecution(ctx, id, authorizationRequest(in))
}
