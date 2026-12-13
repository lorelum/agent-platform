package sqlite

import (
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/agentrun"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"github.com/lorelum/agent-platform/internal/workercontract/customruntime"
)

func TestManagedRunKeepsBoundRevisionAndPodEvidence(t *testing.T) {
	t.Run("report selected", func(t *testing.T) { checkManagedRunBinding(t, true, "original-volume") })
	t.Run("empty selection", func(t *testing.T) { checkManagedRunBinding(t, false, "") })
}

func checkManagedRunBinding(t *testing.T, report bool, wantVolume string) {
	t.Helper()
	ctx, store := t.Context(), openTestStore(t)
	const owner, worker, id = "custom-owner", "ctr-000000000492", "oncall"
	if _, err := store.db.Exec(`INSERT INTO accounts(id,username,password_hash,admin,enabled,credential_revision) VALUES (?,?,'',0,1,1)`, owner, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT INTO containers(id,name,framework,status,owner_user_id,custom_enabled) VALUES (?,'Worker A','omp','running',?,1)`, worker, owner); err != nil {
		t.Fatal(err)
	}
	p := agentrun.ProfileContent{Name: "值班", Model: "offline/summary", SystemInstructions: "第一版"}
	if _, err := store.CreateProfile(ctx, owner, id, "", p); err != nil {
		t.Fatal(err)
	}
	assignTestProfile(t, store, owner, worker, id)
	req := agentrun.Submission{WorkerID: worker, DefinitionID: id, Input: "test", RequestKey: "managed"}
	first, _, err := store.AcceptAgentRun(ctx, owner, req, false)
	if err != nil {
		t.Fatal(err)
	}
	p.ThinkingLevel = "high"
	if report {
		p.Tools = []string{"save_report"}
		p.ToolPolicies = map[string]string{"save_report": "allow"}
	}
	second, err := store.PublishProfile(ctx, owner, id, 1, p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PublishRunDefinition(ctx, owner, id, agentrun.Definition{Model: p.Model, Tools: []string{}, SystemInstructions: "legacy override"}); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("legacy API overwrote managed profile: %v", err)
	}
	j := agentrun.Job{Owner: owner, Run: agentrun.Run{Receipt: first, WorkerID: worker, DefinitionID: id, VolumeUID: "original-volume", ObservedRuntimeVersion: "older-on-worker"}}
	version, bound, err := store.BindAgentRun(ctx, j, "original-pod")
	if err != nil || !bound || version.Revision != second.Revision || version.SystemInstructions != p.SystemInstructions || version.ThinkingLevel != "high" || version.Definition.ContentID() != second.ContentID {
		t.Fatalf("bound definition = %+v, %t, %v", version, bound, err)
	}
	p.SystemInstructions = "第三版"
	if _, err := store.PublishProfile(ctx, owner, id, second.Revision, p); err != nil {
		t.Fatal(err)
	}
	if err := store.SetProfileAssignment(ctx, owner, worker, id, false); err != nil {
		t.Fatal(err)
	}
	r, err := store.GetAgentRun(ctx, owner, first.RunID)
	if err != nil || r.Revision != second.Revision || r.ContentID != second.ContentID || r.RequiredRuntimeVersion != customruntime.Version || r.ObservedRuntimeVersion != "older-on-worker" || r.VolumeUID != wantVolume {
		t.Fatalf("historical binding = %+v, %v", r, err)
	}
	jobs, err := store.PendingAgentRuns(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].RunID != r.RunID || jobs[0].RequiredRuntimeVersion != r.RequiredRuntimeVersion {
		t.Fatalf("observation lost after removal = %+v, %v", jobs, err)
	}
	if replay, fresh, err := store.AcceptAgentRun(ctx, owner, req, false); err != nil || fresh || replay != first {
		t.Fatalf("original receipt = %+v, %t, %v", replay, fresh, err)
	}
}
