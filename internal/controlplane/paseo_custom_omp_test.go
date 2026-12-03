package controlplane

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
)

func TestCustomOMPCatalogOnlyAdvertisesAuthorizedMountedVersion(t *testing.T) {
	bundle := func(revision int) agentconfig.CustomOMPBundle {
		return agentconfig.CustomOMPBundle{
			Definition: json.RawMessage(fmt.Sprintf(`{"schemaVersion":1,"id":"review","revision":%d,"name":"Review","model":"test/model","instructions":"system.md"}`, revision)),
			Files:      map[string]string{fmt.Sprintf("agents/review/%d/system.md", revision): "fixture"},
		}
	}
	digest := func(b agentconfig.CustomOMPBundle) string {
		encoded, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256(encoded))
	}
	v1, v2 := bundle(1), bundle(2)
	notAuthorized := bundle(3)
	staleV2 := bundle(2)
	staleV2.Files["agents/review/2/system.md"] = "stale contents"
	granted := []agentconfig.CustomOMPBundle{v1, v2}
	features, err := matchProjectedCustomOMP(granted, []string{digest(v1), digest(staleV2), digest(notAuthorized)})
	if err != nil || len(features) != 1 || features[0].Revision != 1 {
		t.Fatalf("must show v1 while v2 is still unprojected: %+v, %v", features, err)
	}
	features, err = matchProjectedCustomOMP(granted, []string{digest(v1), digest(v2), digest(notAuthorized)})
	if err != nil || len(features) != 2 || features[0].Revision != 1 || features[1].Revision != 2 {
		t.Fatalf("must show both exact projected and granted versions: %+v, %v", features, err)
	}
}
