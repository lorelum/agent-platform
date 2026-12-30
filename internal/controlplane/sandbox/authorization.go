package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

func (s *Service) modelCapabilityEnabled() bool {
	return s.gateway != nil && s.gatewayClusterIP != ""
}

// authorizeNetwork enforces the single shared permission check across Capabilities,
// new Create requests, dequeue, and provisioning:
// internet deployment flag -> model deployment capability -> caller permissions.
func (s *Service) authorizeNetwork(caller CallerPolicy, network string) error {
	if caller.CallerID == "" {
		return ErrCapabilityForbidden
	}
	if !daemonv1.IsValidNetwork(network) {
		return invalidArg("invalid network")
	}
	if daemonv1.NetworkRequiresInternet(network) && !s.internetEnabled {
		return ErrInternetCapabilityDisabled
	}
	if daemonv1.NetworkRequiresGateway(network) && !s.modelCapabilityEnabled() {
		return ErrModelCapabilityDisabled
	}
	if daemonv1.NetworkRequiresInternet(network) && !caller.AllowInternet {
		return ErrCapabilityForbidden
	}
	if daemonv1.NetworkRequiresGateway(network) && caller.Gateway == nil {
		return ErrCapabilityForbidden
	}
	return nil
}

// Both provisioning and new credential deliveries require the original grant
// and current permission for every capability of the sandbox network.
func (s *Service) authorizeExistingNetwork(ctx context.Context, rec *Sandbox) (*CallerGatewayPolicy, error) {
	caller, err := s.store.ActiveSandboxCaller(ctx, rec.CallerID)
	if err != nil {
		return nil, ErrUnavailable
	}
	return s.checkGrant(caller, rec)
}

func (s *Service) checkGrant(caller CallerPolicy, rec *Sandbox) (*CallerGatewayPolicy, error) {
	if err := s.authorizeNetwork(caller, rec.Network); err != nil {
		return nil, err
	}
	if !daemonv1.NetworkRequiresGateway(rec.Network) {
		return nil, nil
	}
	if ComputeGatewayPolicyFingerprint(caller.Gateway) != rec.GatewayPolicyFingerprint {
		return nil, ErrCapabilityForbidden
	}
	return caller.Gateway, nil
}

func (s *Service) gatewayCleanupTimeout() time.Duration {
	if s.gatewayCallTimeout < defaultGatewayCleanupTimeout {
		return s.gatewayCallTimeout
	}
	return defaultGatewayCleanupTimeout
}

func newGatewayToken() (token string, tokenSHA256 string, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", fmt.Errorf("generate sandbox gateway token: %w", err)
	}
	token = hex.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(token))
	return token, hex.EncodeToString(sum[:]), nil
}

func (s *Service) ensureGatewayAuthForProvisioning(ctx context.Context, rec *Sandbox, deadlineAt time.Time, gwPolicy *CallerGatewayPolicy) (plaintextToken string, proceed, nudge bool) {
	switch rec.GatewayAuthOp {
	case OpSucceeded:
		return "", true, false
	case OpUnknown:
		return "", false, s.failProvisioning(ctx, rec.ID, ReasonGatewayRegistrationUnknown, false)
	case OpRejected:
		return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
	case OpNeverStarted:
		gwCtx, cancel := context.WithTimeout(ctx, s.gatewayCallTimeout)
		instanceID, instErr := s.gateway.ExecutionInstance(gwCtx)
		cancel()
		if instErr != nil || instanceID == "" {
			return "", false, s.failProvisioning(ctx, rec.ID, ReasonGatewayUnavailable, false)
		}

		if _, err := s.authorizeExistingNetwork(ctx, rec); err != nil {
			return "", false, s.provisionAuthorizationFailure(ctx, rec.ID, err)
		}
		tok, tokSHA, err := newGatewayToken()
		if err != nil {
			return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
		}

		// CAS persist intent (op=unknown, cleaned=0, instanceID, tokenSHA256) BEFORE PUT.
		started, err := s.store.BeginGatewayAuthRegister(ctx, rec.ID, instanceID, tokSHA, s.now())
		if err != nil || !started {
			return "", false, false
		}

		putCtx, putCancel := context.WithTimeout(ctx, s.gatewayCallTimeout)
		res := s.gateway.RegisterSandboxAuthorization(putCtx, sandboxGatewayAuthID(rec.ID), GatewayAuthorization{
			TokenSHA256:   tokSHA,
			Protocols:     []string{GatewayProtocolResponses},
			Models:        append([]string(nil), gwPolicy.Models...),
			MaxRequests:   gwPolicy.MaxRequests,
			MaxConcurrent: gwPolicy.MaxConcurrent,
			ExpiresAt:     deadlineAt,
		})
		putCancel()

		persistCtx, persistCancel := context.WithTimeout(context.Background(), detachedPersistTimeout)
		defer persistCancel()

		switch res.Outcome {
		case OpSucceeded:
			if res.InstanceID == "" {
				return "", false, s.failProvisioning(persistCtx, rec.ID, ReasonGatewayRegistrationUnknown, false)
			}
			// Retain late in-flight confirmation even if caller concurrently deleted (state=terminating).
			if err := s.store.ConfirmGatewayAuthRegister(persistCtx, rec.ID, res.InstanceID, s.now()); err != nil {
				s.logger.Error("record sandbox gateway auth confirmation failed", "sandbox_id", rec.ID)
				return "", false, false
			}
			if res.InstanceID != instanceID {
				return "", false, s.failProvisioning(persistCtx, rec.ID, ReasonProvisioningFailed, false)
			}
			refreshed, err := s.store.GetSandboxInternal(persistCtx, rec.ID)
			if err != nil || refreshed.State != StateProvisioning {
				return "", false, true
			}
			*rec = refreshed
			return tok, true, false
		case OpRejected:
			reason := ReasonProvisioningFailed
			if res.CapacityExhausted {
				reason = ReasonGatewayCapacityExhausted
			}
			if err := s.store.RejectGatewayAuthRegister(persistCtx, rec.ID, reason, s.now()); err != nil {
				s.logger.Error("record sandbox gateway auth rejection failed", "sandbox_id", rec.ID)
				return "", false, false
			}
			return "", false, true
		default:
			return "", false, s.failProvisioning(persistCtx, rec.ID, ReasonGatewayRegistrationUnknown, false)
		}
	default:
		return "", false, s.failProvisioning(ctx, rec.ID, ReasonProvisioningFailed, false)
	}
}

// reconcileGatewayAuthCleanup converges gateway authorization cleanup in one place:
//   - Already cleaned / unstarted / rejected -> mark cleaned immediately.
//   - Past deadlineAt -> mark cleaned immediately without contacting gateway.
//   - Before deadlineAt -> bounded Revoke (<= 2s). OpSucceeded clears on Revoke 200 OK;
//     OpUnknown never clears on DELETE 200 OK (prior DELETE cannot fence a delayed PUT).
func (s *Service) reconcileGatewayAuthCleanup(ctx context.Context, rec *Sandbox, physicalDone bool) bool {
	if rec.GatewayAuthCleaned {
		return true
	}
	if !daemonv1.NetworkRequiresGateway(rec.Network) || rec.GatewayAuthOp == OpNeverStarted || rec.GatewayAuthOp == OpRejected {
		if err := s.store.MarkSandboxGatewayAuthCleaned(ctx, rec.ID, s.now()); err != nil {
			s.logger.Error("mark sandbox gateway auth cleaned failed", "sandbox_id", rec.ID)
			return false
		}
		rec.GatewayAuthCleaned = true
		return true
	}

	if rec.DeadlineAt != "" {
		if deadlineAt, err := parseTimestamp(rec.DeadlineAt); err == nil && !s.now().Before(deadlineAt) {
			if err := s.store.MarkSandboxGatewayAuthCleaned(ctx, rec.ID, s.now()); err != nil {
				s.logger.Error("mark expired sandbox gateway auth cleaned failed", "sandbox_id", rec.ID)
				return false
			}
			rec.GatewayAuthCleaned = true
			return true
		}
	}

	if s.gateway != nil && ctx.Err() == nil {
		gwCtx, cancel := context.WithTimeout(ctx, s.gatewayCleanupTimeout())
		res := s.gateway.RevokeSandboxAuthorization(gwCtx, sandboxGatewayAuthID(rec.ID))
		cancel()
		if rec.GatewayAuthOp == OpSucceeded && res.Outcome == OpSucceeded {
			if err := s.store.MarkSandboxGatewayAuthCleaned(ctx, rec.ID, s.now()); err != nil {
				s.logger.Error("mark revoked sandbox gateway auth cleaned failed", "sandbox_id", rec.ID)
				return false
			}
			rec.GatewayAuthCleaned = true
			return true
		}
	}

	if physicalDone && s.pastUnresolvedWindow(*rec) {
		detail := "gateway authorization registration outcome unknown; retaining cleanup obligation until confirmed or expired"
		if rec.GatewayAuthOp == OpSucceeded {
			detail = "gateway authorization revocation unreachable; retaining cleanup obligation until revoked or expired"
		}
		s.flagUnresolved(ctx, *rec, detail)
	}
	return false
}
