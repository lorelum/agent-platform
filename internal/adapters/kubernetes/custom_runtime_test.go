package k8s

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func TestCustomMCPProjectionPreservesTLSOnlyWorker(t *testing.T) {
	const id = "ctr-000000000492"
	legacy := []corev1.Volume{bridgeCredentials(id, false)}
	current := []corev1.Volume{bridgeCredentials(id, true)}
	if volumesDrift(legacy, current) {
		t.Fatal("optional MCP projection would replace a healthy legacy Pod")
	}
	mergeVolumesInto(&legacy, current) // an explicit template replacement
	projection := legacy[0].Projected
	if projection == nil || projection.DefaultMode == nil || *projection.DefaultMode != 0400 || len(projection.Sources) != 2 {
		t.Fatal("template replacement did not deliver private credentials")
	}
	tls, source := projection.Sources[0].Secret, projection.Sources[1].Secret
	if tls == nil || tls.Name != bridgeSecretName(id) || tls.Optional != nil && *tls.Optional || source == nil || source.Name != id+"-custom-mcp" ||
		source.Optional == nil || !*source.Optional || len(source.Items) != 1 || source.Items[0].Key != "source.json" || bridgeTLSDir+"/"+source.Items[0].Path != "/etc/worker-bridge/custom-mcp/source.json" {
		t.Fatal("MCP must be optional and scoped to this Worker; TLS must remain mandatory")
	}
	source.Name = "another-worker-custom-mcp"
	if !volumesDrift(legacy, current) {
		t.Fatal("accepted a different Worker's MCP source")
	}
}
