package controlplane

import (
	"context"
	"errors"

	"github.com/lorelum/agent-platform/internal/agentrun"
	"github.com/lorelum/agent-platform/internal/apperr"
)

// SetAgentConversations wires the Run service before the admission listener starts.
func (s *PaseoAdmission) SetAgentConversations(runs *agentrun.Service) { s.conversations = runs }

func (s *PaseoAdmission) ConversationChanges() <-chan struct{} {
	if s.conversations == nil {
		return nil
	}
	return s.conversations.ConversationChanges()
}

// AgentConversations derives tenant scope from the current Worker. Only the
// Central identity reaches this method, after Central authorizes the operation.
func (s *PaseoAdmission) AgentConversations(ctx context.Context, id, podUID string) (*agentrun.Service, agentrun.Scope, error) {
	var scope agentrun.Scope
	if !paseoWorkerID.MatchString(id) || s == nil || s.conversations == nil {
		return nil, scope, apperr.ErrNotFound
	}
	if podUID == "" {
		return nil, scope, apperr.ErrInvalid
	}
	before, err := s.environment.Get(ctx, id)
	if err != nil {
		return nil, scope, err
	}
	refs, _, err := paseoWorkerRefs(&before)
	if err != nil {
		return nil, scope, err
	}
	if _, ok := refs.Combination.Agents["omp"]; !ok {
		return nil, scope, apperr.ErrNotFound
	}
	owner := before.OwnerUserID
	if owner == "" {
		return nil, scope, paseoFailure(PaseoRevoked)
	}
	user, err := s.accounts.GetAccount(ctx, owner)
	if errors.Is(err, apperr.ErrNotFound) || err == nil && !user.Enabled {
		return nil, scope, paseoFailure(PaseoRevoked)
	}
	if err != nil {
		return nil, scope, err
	}
	scope = agentrun.Scope{Owner: owner, WorkerID: id, PodUID: podUID}
	// The authenticated Run probe verifies the Pod even if the WorkerOps
	// observation connection is briefly down.
	if err := s.conversations.ConversationAvailable(ctx, scope); err != nil {
		if errors.Is(err, agentrun.ErrPodReplaced) {
			return nil, scope, paseoFailure(PaseoTargetChanged)
		}
		return nil, scope, paseoCheckFailure("conversation_target", err)
	}
	after, err := s.environment.Get(ctx, id)
	if err != nil {
		return nil, scope, err
	}
	if after.Status != before.Status || after.PaseoRevision != before.PaseoRevision || after.DesiredRevision != before.DesiredRevision ||
		after.K8sRefsJSON != before.K8sRefsJSON || after.OwnerUserID != owner {
		return nil, scope, paseoFailure(PaseoTargetChanged)
	}
	return s.conversations, scope, ctx.Err()
}
