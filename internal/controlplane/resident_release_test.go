package controlplane_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
)

func TestResidentCheckDoesNotRebuildForMetadataOrDowngradeMissingEvidence(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	creator, _ := newLifecycleServices(store, nil, nil, nil, lifecycleConfig(), nil)
	published := ompResidentCandidate()
	current, err := published.ForAgents([]string{"codex"})
	if err != nil {
		t.Fatal(err)
	}
	refs := environment.K8sRefs{Complete: true, Combination: &current, VolumeClaims: map[string]string{"workspace": "original"}, IdentitySecret: "original-identity"}
	for _, missing := range []bool{false, true} {
		if missing {
			current.MCPVersion = "1"
			published.MCPVersion = ""
		} else {
			current.MCPVersion = ""
			published.MCPVersion = "1"
		}
		raw, err := json.Marshal(refs)
		if err != nil {
			t.Fatal(err)
		}
		id := "metadata-only"
		if missing {
			id = "missing-mcp-evidence"
		}
		if err := store.RegisterEnvironment(ctx, &environment.Container{ID: id, Name: id, Framework: "codex", Status: "released", K8sRefsJSON: string(raw)}); err != nil {
			t.Fatal(err)
		}
		creator.SetResidentReleaseSource(func(context.Context, string) (environment.ResidentRelease, error) {
			return environment.ResidentRelease{Combination: published}, nil
		})
		result, err := creator.CheckResidentUpdate(ctx, id)
		if missing {
			if !errors.Is(err, apperr.ErrConflict) {
				t.Fatal("missing published MCP declaration silently admitted or replaced", result, err)
			}
		} else if err != nil || result.Status != "no_update" {
			t.Fatal("metadata-only difference requested a rebuild", result, err)
		}
		after, err := store.GetContainer(ctx, id)
		if err != nil || after.K8sRefsJSON != string(raw) || after.DesiredRevision != 0 {
			t.Fatal("read-only check changed saved target", after, err)
		}
	}
}

func TestResidentCheckRejectsOnePieceWhenReleaseSourceIsOffline(t *testing.T) {
	ctx := context.Background()
	store := openLifecycleStore(t)
	creator, _ := newLifecycleServices(store, nil, nil, nil, lifecycleConfig(), nil)
	if err := store.RegisterEnvironment(ctx, &environment.Container{ID: "legacy", Name: "legacy", Framework: "codex", Status: "released", K8sRefsJSON: `{"complete":true,"deployment":"legacy"}`}); err != nil {
		t.Fatal(err)
	}
	creator.SetResidentReleaseSource(func(context.Context, string) (environment.ResidentRelease, error) {
		return environment.ResidentRelease{}, errors.New("release source offline")
	})
	if _, err := creator.CheckResidentUpdate(ctx, "legacy"); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("unsupported layout hidden by external release failure: %v", err)
	}
}
