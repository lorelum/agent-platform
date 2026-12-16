package workerbridge

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/lorelum/agent-platform/internal/workercontract"
)

type vectorFrame struct {
	From string
	Text json.RawMessage
	Hex  string
}

type wireVector struct {
	Subprotocol  string
	Path         string
	Messages     []vectorFrame
	StreamsHex   map[string]string
	Alternatives struct {
		TargetMismatch            []vectorFrame
		TerminateWithPendingStdin []vectorFrame
		OMPCatalogStart           []vectorFrame
	}
}

func vectors(t *testing.T) wireVector {
	t.Helper()
	data, err := os.ReadFile("../../contracts/worker-bridge/v2/testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v wireVector
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestWireVectors(t *testing.T) {
	v := vectors(t)
	if v.Subprotocol != subprotocol || v.Path != workercontract.ProcessEndpoint {
		t.Fatalf("wire endpoint: %s %s", v.Subprotocol, v.Path)
	}
	var prepare prepareRequest
	if err := decodeControl(v.Messages[0].Text, &prepare); err != nil || prepare.Type != "PREPARE_START" || !validWriterKey(prepare.WriterKey) {
		t.Fatalf("prepare vector: %+v %v", prepare, err)
	}
	var start startRequest
	if err := decodeControl(v.Messages[2].Text, &start); err != nil || start.Type != "START" || start.PodUID != prepare.PodUID || start.Launch != prepare.Launch || start.Launch != "codex-app-server" || start.Codex == nil || !start.Codex.Goals {
		t.Fatalf("start vector: %+v %v", start, err)
	}
	var ompCatalog startRequest
	if len(v.Alternatives.OMPCatalogStart) != 1 || decodeControl(v.Alternatives.OMPCatalogStart[0].Text, &ompCatalog) != nil ||
		ompCatalog.Launch != "omp-rpc-ui" || ompCatalog.OMP == nil ||
		!ompCatalog.OMP.NoSession || !ompCatalog.OMP.NoSkills || !ompCatalog.OMP.NoTitle {
		t.Fatalf("omp catalog start vector: %+v", ompCatalog)
	}
	var rejected startRequest
	if err := decodeControl([]byte(`{"type":"START","podUid":"fixture-pod","cwd":"/workspace","launch":"omp-rpc-ui","omp":{"noSession":true,"unknownFlag":true}}`), &rejected); err == nil {
		t.Fatal("accepted unknown field in START.omp")
	}
	var streams [3][]byte
	for _, frame := range v.Messages {
		if frame.Hex == "" {
			continue
		}
		data, err := hex.DecodeString(frame.Hex)
		if err != nil || len(data) < 2 {
			t.Fatalf("invalid vector bytes: %q", frame.Hex)
		}
		switch data[0] {
		case stdinTag:
			streams[0] = append(streams[0], data[1:]...)
		case stdoutTag:
			streams[1] = append(streams[1], data[1:]...)
		case stderrTag:
			streams[2] = append(streams[2], data[1:]...)
		default:
			t.Fatalf("unknown vector tag: %x", data[0])
		}
	}
	for i, name := range [...]string{"stdin", "stdout", "stderr"} {
		if got := hex.EncodeToString(streams[i]); got != v.StreamsHex[name] {
			t.Errorf("%s=%s", name, got)
		}
	}
	zero := 0
	cases := []struct {
		got  control
		want json.RawMessage
	}{
		{control{Type: "START_PREPARED"}, v.Messages[1].Text},
		{control{Type: "STARTED", Bytes: maxData}, v.Messages[3].Text},
		{control{Type: "STDIN_CREDIT", Bytes: 4}, v.Messages[5].Text},
		{control{Type: "FINISHED", Reason: "exit", ExitCode: &zero}, v.Messages[len(v.Messages)-1].Text},
		{control{Type: "START_FAILED", Error: "target_mismatch"}, v.Alternatives.TargetMismatch[0].Text},
		{control{Type: "FINISHED", Reason: "terminated", Signal: 9}, v.Alternatives.TerminateWithPendingStdin[3].Text},
	}
	for _, tc := range cases {
		data, err := json.Marshal(tc.got)
		if err != nil || !bytes.Equal(data, tc.want) {
			t.Errorf("control got %s want %s (%v)", data, tc.want, err)
		}
	}
}
