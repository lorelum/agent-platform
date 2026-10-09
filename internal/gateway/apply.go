package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

var (
	ErrConfigWriteUnknown  = errors.New("configuration write outcome unknown")
	ErrConfigWriteRejected = errors.New("configuration write rejected")
	ErrConfigPublishFailed = errors.New("configuration persisted but publication failed")
	ErrConfigApplyTimeout  = errors.New("configuration apply not started before deadline")
)

// ApplyConfirmation is ephemeral and bound to this operation. Its snapshot must
// never be serialized directly (it contains credentials). No operation journal is kept.
type ApplyConfirmation struct {
	Snapshot    *ConfigSnapshot
	Persistence PersistState
	Changed     bool
}

// ApplyConfirmed 按 ADR 0019 persist-first 写入协议生效槽；三个槽共用同一快照与 generation。
func (s *Store) ApplyConfirmed(ctx context.Context, p Protocol, baseURL, apiKey *string) (ApplyConfirmation, error) {
	if err := ctx.Err(); err != nil {
		return ApplyConfirmation{}, fmt.Errorf("%w: %w", ErrConfigApplyTimeout, err)
	}
	state := new(atomic.Uint32)
	req := applyRequest{ctx: ctx, state: state, protocol: p, baseURL: baseURL, apiKey: apiKey, result: make(chan applyResult, 1)}
	select {
	case s.applies <- req:
	case <-ctx.Done():
		return ApplyConfirmation{}, fmt.Errorf("%w: %w", ErrConfigApplyTimeout, ctx.Err())
	case <-s.done:
		return ApplyConfirmation{}, ErrConfigWriteRejected
	}
	select {
	case result := <-req.result:
		return result.confirmation, result.err
	case <-ctx.Done():
		// Prefer an already completed result; cancellation never proves no write occurred.
		select {
		case result := <-req.result:
			return result.confirmation, result.err
		default:
		}
		if state.CompareAndSwap(0, 2) {
			return ApplyConfirmation{}, fmt.Errorf("%w: %w", ErrConfigApplyTimeout, ctx.Err())
		}
		return ApplyConfirmation{}, fmt.Errorf("%w: %w", ErrConfigWriteUnknown, ctx.Err())
	case <-s.done:
		return ApplyConfirmation{}, ErrConfigWriteUnknown
	}
}

func (s *Store) handleApply(lifetime context.Context, req applyRequest) {
	if !req.state.CompareAndSwap(0, 1) {
		req.result <- applyResult{err: ErrConfigApplyTimeout}
		return
	}
	result, err := s.confirmApply(lifetime, req)
	req.result <- applyResult{confirmation: result, err: err}
}

func (s *Store) confirmApply(lifetime context.Context, req applyRequest) (ApplyConfirmation, error) {
	if req.ctx.Err() != nil || lifetime.Err() != nil {
		return ApplyConfirmation{}, ErrConfigApplyTimeout
	}
	ctx, cancel := context.WithTimeout(req.ctx, 15*time.Second)
	stop := context.AfterFunc(lifetime, cancel)
	defer cancel()
	defer stop()
	cur := s.Load()
	if cur == nil {
		return ApplyConfirmation{}, ErrConfigWriteRejected
	}
	slot, configured := cur.slot(req.protocol)
	origin := slot.Origin
	if req.baseURL != nil {
		var err error
		origin, err = validateUpstreamOrigin(*req.baseURL, s.opts.Matrix)
		if err != nil {
			return ApplyConfirmation{}, ErrConfigWriteRejected
		}
	}
	key := slot.APIKey
	if req.apiKey != nil {
		key = *req.apiKey
	}
	// 未配置槽的部分更新没有可沿用的另一半，明确拒绝。
	if origin == nil || ValidateUpstreamAPIKey(key) != nil {
		return ApplyConfirmation{}, ErrConfigWriteRejected
	}
	want := UpstreamSlot{Origin: origin, APIKey: key}
	baseKey, keyKey := req.protocol.slotKeys()
	target := map[string][]byte{baseKey: []byte(origin.String()), keyKey: []byte(key)}

	// Stop the entire producer (including in-flight relist) and abandon its channel.
	// A late send may win its cancellation select, but it can only reach the old channel.
	resumeRV := s.Persist().ResourceVersion
	s.stopObserver()
	defer func() {
		if lifetime.Err() == nil {
			s.startObserver(lifetime, resumeRV)
		}
	}()
	if ctx.Err() != nil {
		return ApplyConfirmation{}, ErrConfigApplyTimeout
	}

	same := configured && origin.String() == slot.Origin.String() && key == slot.APIKey
	if same {
		data, rv, err := s.readForConfirmation(ctx)
		if err == nil && s.matchesTarget(data, req.protocol, want) {
			if strings.TrimSpace(rv) == "" {
				s.sourceFailed("Secret confirmation version unavailable")
				return ApplyConfirmation{}, ErrConfigWriteUnknown
			}
			result, err := s.publish(data, rv, "admin", false)
			if err != nil {
				s.sourceFailed("Secret invalid; target publication unavailable")
				return ApplyConfirmation{}, ErrConfigPublishFailed
			}
			resumeRV = rv
			return result, nil
		}
		if err != nil {
			s.sourceFailed("Secret confirmation unavailable")
		}
		// Equal memory alone is not a durable confirmation. An existing source may
		// need a normal write; a missing source cannot be recreated by PATCH.
	}
	patchCtx, patchCancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
	data, rv, err := s.secret.Patch(patchCtx, target, nil, "")
	patchCancel()
	if err != nil {
		s.writebackFailures.Add(1)
		if errors.Is(err, ErrSecretWriteRejected) || errors.Is(err, ErrSecretConflict) {
			return ApplyConfirmation{}, ErrConfigWriteRejected
		}
		// One bounded read only, never a background write retry. Different current
		// values cannot prove that this operation was not committed and overwritten.
		data, rv, err = s.readForConfirmation(ctx)
		if err != nil || !s.matchesTarget(data, req.protocol, want) {
			if err != nil {
				s.sourceFailed("Secret confirmation unavailable")
			}
			return ApplyConfirmation{}, ErrConfigWriteUnknown
		}
	}
	if !s.matchesTarget(data, req.protocol, want) || strings.TrimSpace(rv) == "" {
		return ApplyConfirmation{}, ErrConfigWriteUnknown
	}
	result, err := s.publish(data, rv, "admin", false)
	if err != nil {
		s.sourceFailed("Persisted Secret invalid; last-known-good retained")
		return ApplyConfirmation{}, ErrConfigPublishFailed
	}
	resumeRV = rv
	return result, nil
}

func (s *Store) readForConfirmation(ctx context.Context) (SecretData, string, error) {
	getCtx, cancel := context.WithTimeout(ctx, s.opts.PatchTimeout)
	defer cancel()
	return s.secret.Get(getCtx)
}

func (s *Store) matchesTarget(data SecretData, p Protocol, want UpstreamSlot) bool {
	return slotMatches(data.Fields, p, want, true, s.opts.Matrix)
}

// publish has exactly one caller goroutine: the controller. The complete Secret
// response supplies both upstream credentials and admin-token for the same RV.
func (s *Store) publish(data SecretData, rv, source string, relist bool) (ApplyConfirmation, error) {
	if strings.TrimSpace(rv) == "" {
		return ApplyConfirmation{}, errors.New("missing source version")
	}
	cur := s.Load()
	changed := !sameSecretContent(cur, cur.adminToken, data.Fields, s.opts.Matrix)
	generation := cur.Generation
	loadedAt := cur.LoadedAt
	if changed {
		generation++
		loadedAt = s.now()
	}
	next, token, err := buildSnapshot(data.Fields, generation, cur.MaxBodyBytes, loadedAt, s.opts.Matrix)
	if err != nil {
		return ApplyConfirmation{}, err
	}
	next.ResourceVersion, next.adminToken = rv, token
	state := PersistState{Status: PersistSynced, ResourceVersion: rv, UpdatedAt: s.now()}
	if source == "secret-watch" && !changed {
		// Preset-only changes do not replace the active configuration snapshot.
		// They still recover source health and advance the observation cursor.
		s.setPersist(state)
		return ApplyConfirmation{Snapshot: cur, Persistence: state}, nil
	}
	s.snap.Store(next)
	s.adminToken.Store(&token)
	s.setPersist(state)
	if changed {
		s.auditLog(source, cur, next)
		if source == "admin" {
			s.switchAdmin.Add(1)
		} else {
			s.switchSecretWatch.Add(1)
		}
		if relist {
			s.relistOverwrites.Add(1)
		}
	}
	return ApplyConfirmation{Snapshot: next, Persistence: state, Changed: changed}, nil
}

func (s *Store) sourceFailed(summary string) {
	state := s.Persist()
	state.Status, state.LastError, state.UpdatedAt = PersistFailed, summary, s.now()
	s.setPersist(state)
}

// Observation generations are channels, not RV arithmetic or wall-clock ordering.
func (s *Store) startObserver(ctx context.Context, rv string) {
	watchCtx, cancel := context.WithCancel(ctx)
	events := make(chan Event, 64)
	done := make(chan struct{})
	s.events, s.observerCancel, s.observerDone = events, cancel, done
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(done)
		s.runWatch(watchCtx, rv, events)
	}()
}

func (s *Store) stopObserver() {
	if s.observerCancel != nil {
		s.observerCancel()
		<-s.observerDone
		s.observerCancel, s.observerDone = nil, nil
	}
}
