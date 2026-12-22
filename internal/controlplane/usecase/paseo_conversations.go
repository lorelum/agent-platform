package usecase

import (
	"context"
	"errors"

	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// SetAgentConversations wires the Run service before the admission listener starts.
func (s *PaseoAdmission) SetAgentConversations(runs *agentrun.Service) {
	s.conversations = runs
	if runs != nil && s.environment != nil {
		s.environment.SetWorkerReleaseNotifier(runs.NotifyWorkerEvents)
	}
}

func (s *PaseoAdmission) ConversationChanges() <-chan struct{} {
	if s.conversations == nil {
		return nil
	}
	return s.conversations.ConversationChanges()
}

// AgentConversations derives tenant scope from the current Worker. Only the
// Central identity reaches this method, after Central authorizes the operation.
func (s *PaseoAdmission) AgentConversations(ctx context.Context, id, podUID string, readHistory bool) (*agentrun.Service, agentrun.Scope, error) {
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
	var credentialUID string
	if readHistory {
		// History is served from SQLite. Revalidate the current credential and
		// published Pod, without probing the execution endpoint on every page.
		var credentialErr error
		if historyCreds, ok := s.credentials.(interface {
			ReadPaseoHistoryPasswordGeneration(context.Context, string) (string, string, error)
		}); ok {
			_, credentialUID, credentialErr = historyCreds.ReadPaseoHistoryPasswordGeneration(ctx, id)
		} else {
			_, credentialUID, credentialErr = s.credentials.ReadPaseoPasswordGeneration(ctx, id)
		}
		if errors.Is(credentialErr, environment.ErrObjectNotFound) || errors.Is(credentialErr, environment.ErrSpecDrift) ||
			errors.Is(credentialErr, environment.ErrConflict) || credentialErr == nil && credentialUID == "" {
			return nil, scope, paseoFailure(PaseoRevoked)
		}
		if credentialErr != nil {
			return nil, scope, paseoCheckFailure("password_secret", credentialErr)
		}
		verifier, ok := s.credentials.(interface {
			VerifyPaseoHistoryTarget(context.Context, string, environment.K8sRefs, string) error
		})
		if !ok {
			return nil, scope, paseoFailure(PaseoTargetUnavailable)
		}
		err = verifier.VerifyPaseoHistoryTarget(ctx, id, *refs, podUID)
	} else {
		scope.RunCapabilities, err = s.conversations.ConversationCapabilities(ctx, scope)
	}
	if err != nil {
		if errors.Is(err, environment.ErrBridgeTargetChanged) || errors.Is(err, agentrun.ErrPodReplaced) {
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
	if readHistory {
		scope.AuthGuard = &agentrun.ConversationAuthGuard{
			PaseoRevision:   after.PaseoRevision,
			DesiredRevision: after.DesiredRevision,
			K8sRefsJSON:     after.K8sRefsJSON,
			PasswordUID:     credentialUID,
		}
	}
	return s.conversations, scope, ctx.Err()
}
