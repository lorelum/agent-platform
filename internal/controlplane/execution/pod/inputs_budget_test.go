package pod

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"testing"

	"github.com/lorelum/agent-platform/internal/controlplane/execution/protocol"
)

func TestInputsExpandedBudgetIncludesPAXHeaders(t *testing.T) {
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	if err := tw.WriteHeader(&tar.Header{Name: "workspace/a", Mode: 0644, Typeflag: tar.TypeReg, Format: tar.FormatPAX, PAXRecords: map[string]string{"comment": string(bytes.Repeat([]byte{'x'}, 256<<10))}}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	b := raw.Bytes()
	var zipped bytes.Buffer
	gz := gzip.NewWriter(&zipped)
	for range 128 {
		if _, err := gz.Write(b[:len(b)-1536]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := gz.Write(b[len(b)-1536:]); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	root, dir := openTestRoot(t)
	_, err := ExtractInputs(root, zipped.Bytes(), InputLimits{MaxArchiveBytes: 64 << 20, MaxEntries: 1, MaxFileBytes: 1, MaxTotalBytes: 1})
	var rejected *RejectError
	if !errors.As(err, &rejected) || rejected.Status != 422 || rejected.Code != protocol.CodeExpandedTooBig {
		t.Fatalf("expected expanded budget rejection, got %v", err)
	}
	if got := listAll(t, dir); len(got) != 0 {
		t.Fatalf("rejected input left files: %v", got)
	}
}
