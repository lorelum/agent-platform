package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
	"github.com/lorelum/agent-platform/internal/controlplane"
	"github.com/lorelum/agent-platform/internal/environment"
)

func TestCustomOMPGrantNeverRebindsRevision(t *testing.T) {
	ctx := context.Background()
	store := openOMPStore(t)
	for _, id := range []string{"one", "two"} {
		input := &controlplane.CreateEnvironmentInput{
			Container:      environment.Container{ID: id, Name: id, Framework: "codex"},
			ResidentAgents: []string{"codex"},
		}
		if _, _, err := store.CreateContainerIdempotent(ctx, input, id, id, 0); err != nil {
			t.Fatal(err)
		}
	}
	bundle := func(revision int, instructions string) agentconfig.CustomOMPBundle {
		return agentconfig.CustomOMPBundle{
			Definition: json.RawMessage(fmt.Sprintf(`{"id":"reviewer","revision":%d,"schemaVersion":1,"name":"Reviewer","model":"local/model","instructions":"prompt.md","tools":[]}`, revision)),
			Files:      map[string]string{fmt.Sprintf("agents/reviewer/%d/prompt.md", revision): instructions},
		}
	}
	for _, version := range []agentconfig.CustomOMPBundle{bundle(1, "original"), bundle(2, "updated")} {
		if err := store.GrantCustomOMP(ctx, "one", version); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.GrantCustomOMP(ctx, "two", bundle(1, "edited in place")); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("rebind published revision: %v", err)
	}
	granted, err := store.CustomOMPBundles(ctx, "one")
	if err != nil || len(granted) != 2 || granted[0].Files["agents/reviewer/1/prompt.md"] != "original" || granted[1].Files["agents/reviewer/2/prompt.md"] != "updated" {
		t.Fatalf("authorized immutable revisions: %#v, %v", granted, err)
	}
	ungranted, err := store.CustomOMPBundles(ctx, "two")
	if err != nil || len(ungranted) != 0 {
		t.Fatalf("unauthorized environment saw published definitions: %#v, %v", ungranted, err)
	}
}
