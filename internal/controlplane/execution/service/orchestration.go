package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"time"

	residentenv "github.com/lorelum/agent-platform/internal/controlplane/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/execution"
	execpod "github.com/lorelum/agent-platform/internal/controlplane/execution/pod"
	"github.com/lorelum/agent-platform/internal/controlplane/execution/protocol"
	"github.com/lorelum/agent-platform/internal/controlplane/native/pi"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

// CleanupGrace bounds collection when CP is offline; it is not another runtime tier.
const CleanupGrace = 30 * time.Second

type executionGateway interface {
	ExecutionInstance(context.Context) (string, error)
	RegisterExecution(context.Context, string, execution.Authorization) (string, error)
	RevokeExecution(context.Context, string) error
}

func (s *Service) SetOrchestration(kube execution.ExecutionOperator, gateway executionGateway, cpImage string) error {
	if kube == nil || gateway == nil || cpImage == "" || s.environments == nil {
		return fmt.Errorf("execution orchestration dependencies missing")
	}
	s.kube, s.gateway, s.cpImage = kube, gateway, cpImage
	return nil
}
func (s *Service) OrchestrationReady() bool {
	return s.kube != nil && s.gateway != nil && s.cpImage != ""
}
func executionDeadline(e execution.Execution) (time.Time, error) {
	created, err := time.Parse("2006-01-02T15:04:05.000Z", e.CreatedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("execution creation timestamp: %w", err)
	}
	return created.Add(time.Duration(e.Call.TimeoutSeconds) * time.Second), nil
}

// Reconcile has one owner (RunReconcile). It never repeats a persisted create intent.
func (s *Service) Reconcile(ctx context.Context) error {
	return s.reconcile(ctx, true)
}

func (s *Service) reconcile(ctx context.Context, scanOrphans bool) error {
	if !s.OrchestrationReady() {
		return fmt.Errorf("execution orchestration not configured")
	}
	work, err := s.store.ListExecutionWork(ctx)
	if err != nil {
		return err
	}
	var known map[string]bool
	if scanOrphans {
		known = make(map[string]bool, len(work))
	}
	var errs []error
	for _, e := range work {
		if scanOrphans {
			known[e.ID] = true
		}
		opCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		err := s.reconcileExecution(opCtx, e)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("execution %s: %w", e.ID, err))
		}
	}
	if !scanOrphans {
		return errors.Join(errs...)
	}
	orphanCtx, cancelOrphans := context.WithTimeout(ctx, 15*time.Second)
	defer cancelOrphans()
	pods, err := s.kube.ListExecutionPods(orphanCtx)
	if err != nil {
		errs = append(errs, err)
	} else {
		for id, uid := range pods {
			if !known[id] {
				record, recordErr := s.store.ExecutionByID(orphanCtx, id)
				if recordErr == nil {
					if !record.CreationStarted || record.State != execution.ExecutionTerminated {
						errs = append(errs, residentenv.ErrConflict)
						continue
					}
					observed, observeErr := s.observeExecution(orphanCtx, record)
					if observeErr != nil {
						errs = append(errs, observeErr)
						continue
					}
					if observed.UID != uid {
						errs = append(errs, residentenv.ErrConflict)
						continue
					}
					if record.PodUID == "" {
						if err := s.store.SetExecutionResourceUIDs(orphanCtx, id, uid, ""); err != nil {
							errs = append(errs, err)
							continue
						}
						record.PodUID = uid
					}
					// A late create reply can outlive an earlier absence check. Reuse the same cleanup owner.
					if err := s.store.SetExecutionResourcesCleaned(orphanCtx, id, false); err != nil {
						errs = append(errs, err)
						continue
					}
					errs = append(errs, s.finishExecution(orphanCtx, record))
					continue
				} else if !errors.Is(recordErr, apperr.ErrNotFound) {
					errs = append(errs, recordErr)
					continue
				}
				// With no DB record, keep the Pod discoverable until its Secret has been removed.
				if err := s.gateway.RevokeExecution(orphanCtx, id); err != nil {
					errs = append(errs, err)
					continue
				}
				if err := s.kube.DeleteExecutionSecret(orphanCtx, id, ""); err != nil {
					errs = append(errs, err)
					continue
				}
				errs = append(errs, s.kube.DeleteExecutionPod(orphanCtx, id, uid))
			}
		}
	}
	secrets, err := s.kube.ListExecutionSecrets(orphanCtx)
	if err != nil {
		errs = append(errs, err)
	} else if pods != nil {
		for id, uid := range secrets {
			if known[id] || pods[id] != "" {
				continue
			}
			record, recordErr := s.store.ExecutionByID(orphanCtx, id)
			if recordErr == nil {
				if !record.CreationStarted || record.State != execution.ExecutionTerminated {
					continue
				}
				if record.SecretUID != "" && record.SecretUID != uid {
					errs = append(errs, residentenv.ErrConflict)
					continue
				}
				if err := s.store.SetExecutionResourcesCleaned(orphanCtx, id, false); err != nil {
					errs = append(errs, err)
					continue
				}
				errs = append(errs, s.finishExecution(orphanCtx, record))
				continue
			}
			if !errors.Is(recordErr, apperr.ErrNotFound) {
				errs = append(errs, recordErr)
				continue
			}
			if err := s.gateway.RevokeExecution(orphanCtx, id); err != nil {
				errs = append(errs, err)
				continue
			}
			errs = append(errs, s.kube.DeleteExecutionSecret(orphanCtx, id, uid))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) reconcileExecution(ctx context.Context, e execution.Execution) error {
	deadline, err := executionDeadline(e)
	if err != nil {
		return err
	}
	if e.State == execution.ExecutionTerminated {
		return s.finishExecution(ctx, e)
	}
	if !e.CreationStarted {
		// Verify stable names even before creation: an unexpected resource cannot be ignored.
		_, err := s.observeExecution(ctx, e)
		if err == nil {
			return fmt.Errorf("execution without create intent has a Pod: %w", residentenv.ErrConflict)
		}
		if !errors.Is(err, residentenv.ErrObjectNotFound) {
			return err
		}
		if _, secretErr := s.kube.ReadExecutionSecret(ctx, e.ID, "", ""); !errors.Is(secretErr, residentenv.ErrObjectNotFound) {
			if secretErr != nil {
				return secretErr
			}
			return residentenv.ErrConflict
		}
		if e.CancelRequestedAt != "" {
			return s.failExecution(ctx, e, "cancelled")
		}
		if !deadline.After(s.now()) || e.Call.TimeoutSeconds < 1 {
			return s.failExecution(ctx, e, "deadline_exceeded")
		}
		return s.startExecutionPod(ctx, e, deadline)
	}
	o, err := s.observeExecution(ctx, e)
	if errors.Is(err, residentenv.ErrObjectNotFound) || errors.Is(err, residentenv.ErrConflict) {
		return s.failExecution(ctx, e, "pod_lost")
	}
	if err != nil {
		return err
	}
	if e.PodUID == "" {
		if err := s.store.SetExecutionResourceUIDs(ctx, e.ID, o.UID, ""); err != nil {
			return err
		}
		e.PodUID = o.UID
	}
	secret, err := s.kube.ReadExecutionSecret(ctx, e.ID, e.SecretUID, e.TokenSHA256)
	if errors.Is(err, residentenv.ErrObjectNotFound) || errors.Is(err, residentenv.ErrConflict) {
		return s.failExecution(ctx, e, "authorization_lost")
	}
	if err != nil {
		return err
	}
	if e.SecretUID == "" {
		if err := s.store.SetExecutionResourceUIDs(ctx, e.ID, "", secret.UID); err != nil {
			return err
		}
		e.SecretUID = secret.UID
	}
	if o.TaskStarted && o.Termination == nil && e.State == execution.ExecutionAccepted {
		if err := s.store.MarkExecutionRunning(ctx, e.ID); err != nil {
			return err
		}
		e.State = execution.ExecutionRunning
	}
	if o.Deadline {
		if o.Termination != nil {
			fact := *o.Termination
			sealed, _, err := s.Terminate(ctx, e.ID, fact, "deadline_exceeded")
			if err != nil {
				return err
			}
			return s.finishExecution(ctx, sealed)
		}
		if o.TaskStarted {
			return nil
		}
		return s.failExecution(ctx, e, "deadline_exceeded")
	}
	if o.Termination != nil {
		e, _, err = s.Terminate(ctx, e.ID, *o.Termination, "")
		if err != nil {
			return err
		}
		return s.finishExecution(ctx, e)
	}
	if e.CancelRequestedAt != "" || !deadline.After(s.now()) {
		if !o.TaskStarted {
			return s.failExecution(ctx, e, stopReason(e))
		}
		if o.IP == "" {
			return fmt.Errorf("running execution has no Pod IP")
		}
		_, err = s.podClient(o.IP, execpod.CollectorPort, secret.Key).Stop(ctx)
		return err // stop acknowledgement is not a kubelet termination fact.
	}
	instance, err := s.gateway.ExecutionInstance(ctx)
	if err != nil {
		return err
	}
	if instance != e.GatewayInstance {
		return s.failExecution(ctx, e, "authorization_lost")
	}
	if o.InputsWaiting && o.IP != "" {
		f, err := s.files.Open(KindInput, e.ID)
		if err != nil {
			return err
		}
		defer f.Close()
		input, err := io.ReadAll(io.LimitReader(f, InputArchiveLimit()+1))
		if err != nil {
			return err
		}
		_, err = s.podClient(o.IP, execpod.InputsPort, secret.Key).Inputs(ctx, input)
		if protocol.IsStatus(err, http.StatusConflict, protocol.CodeInputsReceived) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}
func stopReason(e execution.Execution) string {
	if e.CancelRequestedAt != "" {
		return "cancelled"
	}
	return "deadline_exceeded"
}

func (s *Service) startExecutionPod(ctx context.Context, e execution.Execution, deadline time.Time) error {
	instance, err := s.gateway.ExecutionInstance(ctx)
	if err != nil {
		return err
	}
	token := make([]byte, 32)
	key := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return fmt.Errorf("execution token random source: %w", err)
	}
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("execution key random source: %w", err)
	}
	// The Pod key-file loader trims whitespace; use hex text for both credentials.
	token = []byte(hex.EncodeToString(token))
	key = []byte(hex.EncodeToString(key))
	digest := sha256.Sum256(token)
	hash := hex.EncodeToString(digest[:])
	if err := s.store.BeginExecutionCreation(ctx, e.ID, hash, instance); err != nil {
		return err
	}
	e.CreationStarted, e.TokenSHA256, e.GatewayInstance = true, hash, instance
	registered, err := s.gateway.RegisterExecution(ctx, e.ID, execution.Authorization{TokenSHA256: hash, Protocols: e.Protocols, Models: e.Models, MaxRequests: e.MaxRequests, MaxConcurrent: e.MaxConcurrent, ExpiresAt: deadline})
	if err != nil || registered != instance {
		reason := "authorization_lost"
		if !deadline.After(s.now()) {
			reason = "deadline_exceeded"
		}
		return s.failExecution(ctx, e, reason)
	}
	// Admission may have been cancelled while registration was in flight.
	current, err := s.store.GetExecution(ctx, e.CallerID, e.ID)
	if err != nil {
		return err
	}
	if current.CancelRequestedAt != "" || !deadline.After(s.now()) {
		return s.failExecution(ctx, current, stopReason(current))
	}
	secretUID, err := s.kube.CreateExecutionSecret(ctx, e.ID, token, key)
	if err != nil {
		return s.failExecution(ctx, e, "create_failed")
	}
	e.SecretUID = secretUID
	if err := s.store.SetExecutionResourceUIDs(ctx, e.ID, "", secretUID); err != nil {
		return err
	}
	remaining := int64(math.Ceil(deadline.Sub(s.now()).Seconds()))
	if remaining < 1 {
		return s.failExecution(ctx, e, "deadline_exceeded")
	}
	o, err := s.kube.CreateExecutionPod(ctx, s.executionPodSpec(e, remaining+int64(CleanupGrace/time.Second)))
	if err != nil {
		cleanupErr := s.failExecution(ctx, e, "create_failed")
		if errors.Is(err, residentenv.ErrConflict) {
			return errors.Join(err, cleanupErr)
		}
		return cleanupErr
	}
	return s.store.SetExecutionResourceUIDs(ctx, e.ID, o.UID, secretUID)
}

func (s *Service) failExecution(ctx context.Context, e execution.Execution, reason string) error {
	e, _, err := s.Terminate(ctx, e.ID, execution.Termination{Source: "cp", Reason: reason}, reason)
	if err != nil {
		return err
	}
	return s.finishExecution(ctx, e)
}

func (s *Service) podClient(ip string, port int, key []byte) *protocol.Client {
	return &protocol.Client{BaseURL: "http://" + net.JoinHostPort(ip, strconv.Itoa(port)), Key: key, HTTP: s.podHTTP}
}
func (s *Service) finishExecution(ctx context.Context, e execution.Execution) error {
	if err := s.gateway.RevokeExecution(ctx, e.ID); err != nil {
		return err
	}
	var secret execution.ExecutionSecret
	var readErr error
	secretRead := false
	if e.SecretUID == "" && e.CreationStarted {
		secret, readErr = s.kube.ReadExecutionSecret(ctx, e.ID, "", e.TokenSHA256)
		secretRead = true
		if readErr != nil && !errors.Is(readErr, residentenv.ErrObjectNotFound) {
			return readErr
		}
		if readErr == nil {
			e.SecretUID = secret.UID
			if err := s.store.SetExecutionResourceUIDs(ctx, e.ID, "", secret.UID); err != nil {
				return err
			}
		}
	}
	o, err := s.observeExecution(ctx, e)
	missing := errors.Is(err, residentenv.ErrObjectNotFound)
	identityLost := errors.Is(err, residentenv.ErrConflict) && e.Termination.Reason == "pod_lost"
	if identityLost {
		if e.PodUID == "" {
			return residentenv.ErrConflict
		}
		missing = true
	}
	if err != nil && !missing {
		return err
	}
	notifyCollectorDone := !missing && !o.Deleting && o.IP != ""
	needsSecret := !missing && (e.Artifact.Reason == execution.ArtifactNotCollected ||
		(e.Artifact.State == execution.ArtifactAvailable && notifyCollectorDone) ||
		(o.TaskStarted && o.Termination == nil && !o.Deadline))
	if needsSecret && !secretRead {
		secret, readErr = s.kube.ReadExecutionSecret(ctx, e.ID, e.SecretUID, e.TokenSHA256)
	}
	if !missing && e.Artifact.Reason == execution.ArtifactNotCollected {
		if readErr == nil && o.Termination != nil && !o.Deadline && o.IP != "" {
			client := s.podClient(o.IP, execpod.CollectorPort, secret.Key)
			collected, collectErr := client.Collect(ctx)
			if collectErr == nil {
				bundle, bundleErr := client.Bundle(ctx, collected)
				if bundleErr == nil {
					bundleErr = s.PutArtifact(ctx, e.ID, bytes.NewReader(bundle))
				}
				if bundleErr != nil {
					collectErr = bundleErr
				} else {
					e.Artifact.State = execution.ArtifactAvailable
				}
			}
			if collectErr != nil {
				// Never log task-controlled error bodies or secret values.
				var mismatch *protocol.BundleMismatchError
				if errors.As(collectErr, &mismatch) {
					s.logger.Error("execution bundle mismatch", "id", e.ID, "expectedSHA256", mismatch.ExpectedSHA256, "actualSHA256", mismatch.ActualSHA256)
				}
				if err := s.FailArtifact(ctx, e.ID, "collect_failed"); err != nil && !errors.Is(err, apperr.ErrConflict) {
					return err
				}
			}
		} else {
			reason := "collect_failed"
			if o.Deadline {
				reason = "deadline_exceeded"
			}
			if err := s.FailArtifact(ctx, e.ID, reason); err != nil && !errors.Is(err, apperr.ErrConflict) {
				return err
			}
		}
	}
	if missing && e.Artifact.Reason == execution.ArtifactNotCollected {
		if err := s.FailArtifact(ctx, e.ID, "pod_lost"); err != nil && !errors.Is(err, apperr.ErrConflict) {
			return err
		}
	}
	var controlErr error
	if e.Artifact.State == execution.ArtifactAvailable && notifyCollectorDone {
		if readErr == nil {
			controlErr = s.podClient(o.IP, execpod.CollectorPort, secret.Key).Done(ctx)
		} else {
			controlErr = readErr
		}
	}
	if !missing && o.TaskStarted && o.Termination == nil && !o.Deadline {
		if readErr == nil && o.IP != "" {
			_, controlErr = s.podClient(o.IP, execpod.CollectorPort, secret.Key).Stop(ctx)
		}
	}
	// Infrastructure termination cannot authorize another run; physical deletion also stops an unresponsive task.
	if !identityLost {
		if err := s.kube.DeleteExecutionPod(ctx, e.ID, e.PodUID); err != nil {
			return err
		}
	}
	// Deletion is asynchronous. Do not remove secrets or declare cleanup until absence is confirmed.
	if !identityLost {
		if _, err := s.observeExecution(ctx, e); !errors.Is(err, residentenv.ErrObjectNotFound) {
			if err != nil {
				return err
			}
			return nil
		}
	}
	if err := s.kube.DeleteExecutionSecret(ctx, e.ID, e.SecretUID); err != nil {
		return err
	}
	return errors.Join(controlErr, s.store.SetExecutionResourcesCleaned(ctx, e.ID, true))
}

func (s *Service) RunReconcile(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var nextScan time.Time
	for {
		now := time.Now()
		scan := !now.Before(nextScan)
		if scan {
			nextScan = now.Add(30 * time.Second)
		}
		if err := s.reconcile(ctx, scan); err != nil && ctx.Err() == nil {
			s.logger.Error("execution reconcile failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) executionPodSpec(e execution.Execution, seconds int64) execution.ExecutionPodSpec {
	deps, _ := json.Marshal(e.Dependencies) // only strings: encoding cannot fail
	excludes := make([]string, 0, len(e.Dependencies))
	for _, d := range e.Dependencies {
		excludes = append(excludes, "workspace/"+d.To)
	}
	api := pi.GatewayAPI(e.Call.Protocol)
	return execution.ExecutionPodSpec{ID: e.ID, Name: "ap-" + e.ID, SecretName: "ap-" + e.ID, RuntimeImage: e.RuntimeImage, EnvironmentImage: e.EnvironmentImage, CPImage: e.CPImage, TokenSecretKey: "token", CollectionSecretKey: "key", DeadlineSeconds: seconds, WrapperArgs: pi.WrapperArgs(e.Call.PromptFile, e.Call.PiArgs), GatewayAPI: api, ModelID: e.Call.Model, DependencyMap: string(deps), CollectDirs: []string{"workspace", "session", "logs"}, CollectExclude: excludes}
}
func (s *Service) observeExecution(ctx context.Context, e execution.Execution) (execution.ExecutionObservation, error) {
	return s.kube.ObserveExecution(ctx, s.executionPodSpec(e, int64(e.Call.TimeoutSeconds)+int64(CleanupGrace/time.Second)), e.PodUID)
}
