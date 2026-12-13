package agentrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	wire "github.com/lorelum/agent-platform/contracts/agent-run/v1"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
)

var ErrArtifactUnavailable = errors.New("original report is missing, damaged, or the original volume was replaced")

type artifactTarget interface {
	ReportVolumeUID() string
	Artifacts(context.Context, string, wire.ArtifactQuery) ([]wire.Artifact, error)
	Artifact(context.Context, string, string, wire.ArtifactQuery) ([]byte, error)
}

func validArtifacts(artifacts []wire.Artifact) bool {
	if len(artifacts) > wire.MaxArtifacts {
		return false
	}
	seen := make(map[string]bool, len(artifacts))
	for _, a := range artifacts {
		if !a.Valid() || seen[a.ID] {
			return false
		}
		seen[a.ID] = true
	}
	return true
}

func (s *Service) reportTarget(ctx context.Context, owner string, run Run) (artifactTarget, error) {
	if s.workers == nil {
		return nil, ErrUnavailable
	}
	target, err := s.workers.Target(ctx, Job{Run: run, Owner: owner})
	if err != nil {
		if errors.Is(err, ErrArtifactUnavailable) {
			return nil, err
		}
		return nil, fmt.Errorf("report Worker is unavailable: %w", ErrUnavailable)
	}
	reports, ok := target.(artifactTarget)
	if !ok || reports.ReportVolumeUID() == "" {
		return nil, ErrUnavailable
	}
	if reports.ReportVolumeUID() != run.VolumeUID {
		return nil, ErrArtifactUnavailable
	}
	return reports, nil
}

// RefreshArtifacts recovers the index without treating a new Pod as evidence of
// the old process's outcome.
func (s *Service) RefreshArtifacts(ctx context.Context, owner, id string) (Run, error) {
	run, err := s.Get(ctx, owner, id)
	if err != nil || run.VolumeUID == "" {
		return run, err
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	target, err := s.reportTarget(ctx, owner, run)
	if err != nil {
		return run, err
	}
	artifacts, err := target.Artifacts(ctx, id, wire.ArtifactQuery{ConversationID: run.ConversationID, VolumeUID: run.VolumeUID})
	if err != nil {
		return run, err
	}
	if !validArtifacts(artifacts) {
		return run, ErrArtifactUnavailable
	}
	if err := s.store.RecordRunArtifacts(ctx, owner, id, run.VolumeUID, artifacts); err != nil {
		return run, err
	}
	return s.Get(ctx, owner, id)
}

func (s *Service) DownloadArtifact(ctx context.Context, owner, id, artifactID string) (wire.Artifact, []byte, error) {
	run, err := s.Get(ctx, owner, id)
	if err != nil {
		return wire.Artifact{}, nil, err
	}
	for _, a := range run.Artifacts {
		if a.ID != artifactID {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		target, err := s.reportTarget(ctx, owner, run)
		if err != nil {
			return a, nil, err
		}
		contents, err := target.Artifact(ctx, id, a.ID, wire.ArtifactQuery{ConversationID: run.ConversationID, VolumeUID: run.VolumeUID})
		if err != nil {
			return a, nil, err
		}
		hash := sha256.Sum256(contents)
		if int64(len(contents)) != a.Size || hex.EncodeToString(hash[:]) != a.SHA256 {
			return a, nil, ErrArtifactUnavailable
		}
		return a, contents, nil
	}
	return wire.Artifact{}, nil, apperr.ErrNotFound
}
