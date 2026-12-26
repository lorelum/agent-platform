package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CorrelationRecord stores strictly non-sensitive correlation IDs, pre-generated
// operation keys, timings, and verification summaries. Never stores Bearer tokens,
// raw environment secrets, or command stdin.
type CorrelationRecord struct {
	RunID             string           `json:"runId"`
	BaseURL           string           `json:"baseUrl"`
	Template          string           `json:"template"`
	CreateKey         string           `json:"createKey"`
	UploadDirKey      string           `json:"uploadDirKey"`
	UploadFileKey     string           `json:"uploadFileKey"`
	Exec1Key          string           `json:"exec1Key"`
	Exec2Key          string           `json:"exec2Key"`
	SandboxID         string           `json:"sandboxId,omitempty"`
	PodUID            string           `json:"podUid,omitempty"`
	DeadlineAt        string           `json:"deadlineAt,omitempty"`
	State             string           `json:"state,omitempty"`
	TerminationReason string           `json:"terminationReason,omitempty"`
	Exec1ID           string           `json:"exec1Id,omitempty"`
	Exec2ID           string           `json:"exec2Id,omitempty"`
	ExportSHA256      string           `json:"exportSha256,omitempty"`
	ExportBytes       int64            `json:"exportBytes,omitempty"`
	ExportEntries     int              `json:"exportEntries,omitempty"`
	TimingsMs         map[string]int64 `json:"timingsMs"`
	Delivered         bool             `json:"delivered"`
	Deleted           bool             `json:"deleted"`
	Recovered         []string         `json:"recovered,omitempty"`
	LastError         string           `json:"lastError,omitempty"`
}

type RunOptions struct {
	BaseURL            string
	Template           string
	OutDir             string
	TTLSeconds         int
	IdleTimeoutSeconds int
	WaitMs             int
	LogSliceBytes      int64
	PollInterval       time.Duration
	Committer          DiskCommitter
}

type SmokeRunner struct {
	client *Client
	opts   RunOptions
	record CorrelationRecord
}

func NewSmokeRunner(client *Client, opts RunOptions) (*SmokeRunner, error) {
	if opts.Template == "" {
		return nil, errors.New("template is required")
	}
	if opts.OutDir == "" {
		return nil, errors.New("outDir is required")
	}
	if opts.TTLSeconds <= 0 {
		opts.TTLSeconds = 600
	}
	if opts.IdleTimeoutSeconds <= 0 {
		opts.IdleTimeoutSeconds = 300
	}
	if opts.WaitMs <= 0 {
		opts.WaitMs = 30000
	}
	if opts.LogSliceBytes <= 0 {
		opts.LogSliceBytes = 1024 * 1024
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 500 * time.Millisecond
	}
	if opts.Committer == nil {
		opts.Committer = OSDiskCommitter{}
	}
	runID, err := randomHex(6)
	if err != nil {
		return nil, err
	}
	rec := CorrelationRecord{
		RunID:         runID,
		BaseURL:       opts.BaseURL,
		Template:      opts.Template,
		CreateKey:     "smoke-" + runID + "-create",
		UploadDirKey:  "smoke-" + runID + "-upload-dir",
		UploadFileKey: "smoke-" + runID + "-upload-file",
		Exec1Key:      "smoke-" + runID + "-exec-1",
		Exec2Key:      "smoke-" + runID + "-exec-2",
		TimingsMs:     make(map[string]int64),
	}
	return &SmokeRunner{client: client, opts: opts, record: rec}, nil
}

func (r *SmokeRunner) Record() CorrelationRecord {
	return r.record
}

func (r *SmokeRunner) saveCorrelation() error {
	data, err := json.MarshalIndent(r.record, "", "  ")
	if err != nil {
		return err
	}
	return r.opts.Committer.WriteAtomic(filepath.Join(r.opts.OutDir, "correlation.json"), data)
}

func (r *SmokeRunner) Run(ctx context.Context) (retErr error) {
	if err := os.MkdirAll(r.opts.OutDir, 0o755); err != nil {
		return fmt.Errorf("create outDir: %w", err)
	}
	if err := r.saveCorrelation(); err != nil {
		return fmt.Errorf("persist initial correlation keys: %w", err)
	}
	defer func() {
		if retErr != nil {
			r.record.LastError = retErr.Error()
		}
		if err := r.saveCorrelation(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("persist final correlation: %w", err))
		}
	}()

	// 1. Capabilities & template discovery (offline contract)
	t0 := time.Now()
	caps, err := r.client.GetCapabilities(ctx)
	if err != nil {
		return fmt.Errorf("get capabilities: %w", err)
	}
	if caps.ContractVersion != "v1" {
		return fmt.Errorf("unexpected contractVersion %q", caps.ContractVersion)
	}
	execMax := caps.Limits.ExecTimeoutSeconds.Max
	if execMax < 3600 || execMax > 25200 {
		return fmt.Errorf("invalid limits.execTimeoutSeconds.max: %d", execMax)
	}
	if caps.ModelCapabilityEnabled {
		return errors.New("expected modelCapabilityEnabled=false in Slice A offline mode")
	}
	if len(caps.AllowedNetworks) != 1 || caps.AllowedNetworks[0] != "none" {
		return fmt.Errorf("unexpected allowedNetworks %v", caps.AllowedNetworks)
	}
	tmpl, err := r.client.GetTemplate(ctx, r.opts.Template)
	if err != nil {
		return fmt.Errorf("get template %q: %w", r.opts.Template, err)
	}
	if tmpl.Platform != "linux/amd64" || tmpl.DefaultNetwork != "none" {
		return fmt.Errorf("unexpected template metadata platform=%q network=%q", tmpl.Platform, tmpl.DefaultNetwork)
	}
	if !strings.Contains(tmpl.ImageDigest, "@sha256:") || !strings.Contains(tmpl.DaemonImageDigest, "@sha256:") {
		return errors.New("template image digests must be pinned with @sha256:")
	}
	r.record.TimingsMs["discovery"] = time.Since(t0).Milliseconds()

	// 2. Create sandbox with pre-saved createKey (recover via GET create-keys on ambiguous transport drop)
	tCreate := time.Now()
	sbx, status, loc, err := r.client.CreateSandbox(ctx, r.record.CreateKey, SandboxCreateRequest{
		Template:           r.opts.Template,
		Network:            "none",
		TTLSeconds:         r.opts.TTLSeconds,
		IdleTimeoutSeconds: r.opts.IdleTimeoutSeconds,
		Labels:             map[string]string{"smoke-run": r.record.RunID},
	})
	if err != nil && r.canRecover("create", err) {
		lk, lookErr := r.client.GetSandboxByCreateKey(ctx, r.record.CreateKey)
		if lookErr != nil {
			return errors.Join(err, lookErr)
		}
		if lk.CreateKey != r.record.CreateKey {
			return errors.New("unexpected recovered creation key")
		}
		sbx, status, err = lk.Sandbox, http.StatusOK, nil
	}
	if err != nil {
		return fmt.Errorf("create sandbox: %w", err)
	}
	if status == http.StatusAccepted && loc != "/v1/sandboxes/"+sbx.ID {
		return fmt.Errorf("unexpected Location header %q for sandbox %s", loc, sbx.ID)
	}
	if sbx.ID == "" || sbx.CreateKey != r.record.CreateKey {
		return errors.New("unexpected creation receipt")
	}
	r.record.SandboxID = sbx.ID
	r.record.State = sbx.State
	r.record.TimingsMs["createAccept"] = time.Since(tCreate).Milliseconds()
	if err := r.saveCorrelation(); err != nil {
		return fmt.Errorf("persist correlation: %w", err)
	}

	// 3. Poll until ready
	tWaitReady := time.Now()
	sbx, err = r.waitForReady(ctx, sbx.ID)
	if err != nil {
		return err
	}
	if sbx.ID != r.record.SandboxID || sbx.CreateKey != r.record.CreateKey || sbx.PodUID == nil || *sbx.PodUID == "" {
		return errors.New("sandbox ready without podUid")
	}
	if sbx.ExecMaxTimeoutSeconds == nil || *sbx.ExecMaxTimeoutSeconds < 3600 || *sbx.ExecMaxTimeoutSeconds > execMax {
		return errors.New("missing or inconsistent ready execMaxTimeoutSeconds")
	}
	r.record.PodUID = *sbx.PodUID
	r.record.State = sbx.State
	if sbx.DeadlineAt != nil {
		r.record.DeadlineAt = *sbx.DeadlineAt
	}
	r.record.TimingsMs["readyWait"] = time.Since(tWaitReady).Milliseconds()
	if err := r.saveCorrelation(); err != nil {
		return fmt.Errorf("persist correlation: %w", err)
	}

	// 4. Upload project tar.gz + single-file replace
	spec := fixtureForRun(r.record.RunID)
	tarGz, tarSHA, err := buildFixtureTarGz(spec)
	if err != nil {
		return fmt.Errorf("build fixture tar.gz: %w", err)
	}
	tUp := time.Now()
	dirReceipt, dirStatus, err := r.uploadWithRecovery(ctx, sbx.ID, r.record.UploadDirKey, "directory", "/work/workspace", "application/gzip", tarSHA, tarGz)
	if err != nil {
		return fmt.Errorf("upload directory: %w", err)
	}
	if dirStatus != http.StatusCreated && dirStatus != http.StatusOK {
		return fmt.Errorf("unexpected upload directory status %d", dirStatus)
	}
	if dirReceipt.SandboxID != sbx.ID || dirReceipt.UploadKey != r.record.UploadDirKey || dirReceipt.Status != "committed" || dirReceipt.ContentSHA256 != tarSHA {
		return fmt.Errorf("unexpected directory upload receipt status=%q sha=%q", dirReceipt.Status, dirReceipt.ContentSHA256)
	}
	fileSum := sha256.Sum256([]byte(spec.ReplacedText))
	fileSHA := hex.EncodeToString(fileSum[:])
	fileReceipt, _, err := r.uploadWithRecovery(ctx, sbx.ID, r.record.UploadFileKey, "file", "/work/workspace/replaced.txt", "application/octet-stream", fileSHA, []byte(spec.ReplacedText))
	if err != nil {
		return fmt.Errorf("upload single file: %w", err)
	}
	if fileReceipt.SandboxID != sbx.ID || fileReceipt.UploadKey != r.record.UploadFileKey || fileReceipt.Status != "committed" || fileReceipt.ContentSHA256 != fileSHA {
		return fmt.Errorf("unexpected single-file receipt status=%q sha=%q", fileReceipt.Status, fileReceipt.ContentSHA256)
	}
	r.record.TimingsMs["upload"] = time.Since(tUp).Milliseconds()

	// 5. Round 1 Exec: read input, write workspace + HOME markers, emit stdout & stderr
	marker := "ap-marker-" + r.record.RunID
	tE1 := time.Now()
	cmd1 := fmt.Sprintf(
		`set -eu; grep -q %q /work/workspace/input.txt; grep -q %q /work/workspace/replaced.txt; /work/workspace/run.sh r1; printf '%%s\n' %q > /work/workspace/round1.marker; printf '%%s\n' %q > "$HOME/round1.home"; printf 'round1-result:%%s\n' %q > /work/workspace/result-1.txt; echo "r1-stdout:%s"; echo "r1-stderr:%s" >&2`,
		"smoke-input-"+r.record.RunID,
		"replaced-initial-"+r.record.RunID,
		marker, marker, marker, marker, marker,
	)
	exec1, err := r.runExecAndWait(ctx, sbx.ID, r.record.Exec1Key, SandboxExecRequest{
		Argv:           []string{"/bin/sh", "-c", cmd1},
		Cwd:            "/work/workspace",
		TimeoutSeconds: 60,
	})
	if err != nil {
		return fmt.Errorf("round 1 exec: %w", err)
	}
	r.record.TimingsMs["exec1"] = time.Since(tE1).Milliseconds()
	if exec1.Status != "succeeded" || exec1.ExitCode == nil || *exec1.ExitCode != 0 || exec1.Source != "sandbox" {
		return fmt.Errorf("round 1 failed: status=%s exitCode=%v source=%s", exec1.Status, exec1.ExitCode, exec1.Source)
	}

	// 6. Round 2 Exec: verify round 1 workspace + HOME persisted, modify replaced.txt, emit result-2.txt
	tE2 := time.Now()
	cmd2 := fmt.Sprintf(
		`set -eu; test "$(cat /work/workspace/round1.marker)" = %q; test "$(cat "$HOME/round1.home")" = %q; printf 'modified-in-round2:%%s\n' %q > /work/workspace/replaced.txt; printf 'round2-result:%%s\n' %q > /work/workspace/result-2.txt; echo "r2-stdout:%s"; echo "r2-stderr:%s" >&2`,
		marker, marker, marker, marker, marker, marker,
	)
	exec2, err := r.runExecAndWait(ctx, sbx.ID, r.record.Exec2Key, SandboxExecRequest{
		Argv:           []string{"/bin/sh", "-c", cmd2},
		Cwd:            "/work/workspace",
		TimeoutSeconds: 60,
	})
	if err != nil {
		return fmt.Errorf("round 2 exec: %w", err)
	}
	r.record.TimingsMs["exec2"] = time.Since(tE2).Milliseconds()
	if exec2.ExecID == exec1.ExecID {
		return errors.New("round 2 returned identical execId as round 1")
	}
	if exec2.Status != "succeeded" || exec2.ExitCode == nil || *exec2.ExitCode != 0 || exec2.Source != "sandbox" {
		return fmt.Errorf("round 2 failed: status=%s exitCode=%v source=%s", exec2.Status, exec2.ExitCode, exec2.Source)
	}

	// Verify same Pod UID & original upload receipt immutable after file modification
	afterExec, err := r.client.GetSandbox(ctx, sbx.ID)
	if err != nil {
		return fmt.Errorf("re-check sandbox after execs: %w", err)
	}
	if afterExec.PodUID == nil || *afterExec.PodUID != r.record.PodUID {
		return fmt.Errorf("sandbox podUid changed across rounds: before=%s after=%v", r.record.PodUID, afterExec.PodUID)
	}
	origFileReceipt, err := r.client.GetUploadByKey(ctx, sbx.ID, r.record.UploadFileKey)
	if err != nil {
		return fmt.Errorf("re-read original file upload receipt: %w", err)
	}
	if !sameUpload(origFileReceipt, fileReceipt) {
		return fmt.Errorf("original upload receipt mutated: got %s want %s", origFileReceipt.ContentSHA256, fileSHA)
	}

	// 7. Deliver logs + export and atomically commit to disk BEFORE any DELETE.
	tDeliver := time.Now()
	if err := r.DeliverArtifacts(ctx, sbx.ID, r.record.PodUID, exec1, exec2, marker); err != nil {
		// CRITICAL CONTRACT: never issue DELETE when log/export verification or disk write fails!
		return fmt.Errorf("delivery failed (sandbox %s preserved for retry until %s): %w", sbx.ID, r.record.DeadlineAt, err)
	}
	r.record.Delivered = true
	r.record.TimingsMs["deliver"] = time.Since(tDeliver).Milliseconds()
	if err := r.saveCorrelation(); err != nil {
		return fmt.Errorf("persist correlation: %w", err)
	}

	// 8. Delete & wait until terminated + verify retention semantics
	tDel := time.Now()
	_, delStatus, err := r.client.DeleteSandbox(ctx, sbx.ID)
	if err != nil {
		return fmt.Errorf("delete sandbox: %w", err)
	}
	r.record.TimingsMs["deleteAccept"] = time.Since(tDel).Milliseconds()
	if delStatus != http.StatusAccepted && delStatus != http.StatusOK {
		return fmt.Errorf("unexpected delete status %d", delStatus)
	}

	termSbx, err := r.waitForTerminated(ctx, sbx.ID)
	if err != nil {
		return err
	}
	r.record.State = termSbx.State
	if !r.matchesTermination(termSbx) {
		return errors.New("expected original sandbox terminated by caller with content unavailable")
	}
	r.record.TerminationReason = *termSbx.TerminationReason
	r.record.Deleted = true
	r.record.TimingsMs["terminateReclaim"] = time.Since(tDel).Milliseconds()
	retained, err := r.client.GetSandboxByCreateKey(ctx, r.record.CreateKey)
	if err != nil {
		return fmt.Errorf("retention createKey lookup: %w", err)
	}
	if retained.CreateKey != r.record.CreateKey || !r.matchesTermination(retained.Sandbox) {
		return errors.New("retained sandbox differs from deleted instance")
	}
	for _, original := range []SandboxUploadReceipt{dirReceipt, fileReceipt} {
		got, err := r.client.GetUploadByKey(ctx, sbx.ID, original.UploadKey)
		if err != nil {
			return fmt.Errorf("retention upload lookup: %w", err)
		}
		if got.ContentAvailable || !sameUpload(got, original) {
			return errors.New("retained upload changed or still available")
		}
	}
	for _, original := range []SandboxExecView{exec1, exec2} {
		got, err := r.client.GetExecByKey(ctx, sbx.ID, original.OpKey)
		if err != nil {
			return fmt.Errorf("retention exec lookup: %w", err)
		}
		if got.ContentAvailable || got.SandboxID != sbx.ID || got.ExecID != original.ExecID ||
			got.OpKey != original.OpKey || got.RequestFingerprint != original.RequestFingerprint ||
			got.Status != original.Status || got.ExitCode == nil || *got.ExitCode != *original.ExitCode ||
			got.StdoutBytes != original.StdoutBytes || got.StderrBytes != original.StderrBytes ||
			got.StdoutRetainedBytes != original.StdoutRetainedBytes || got.StderrRetainedBytes != original.StderrRetainedBytes ||
			got.StdoutTruncated || got.StderrTruncated {
			return errors.New("retained exec changed or still available")
		}
	}
	if err := r.expectStatus410(ctx, func() error {
		_, e := r.client.GetExecLogSlice(ctx, sbx.ID, exec1.ExecID, "stdout", 0, 1024)
		return e
	}); err != nil {
		return fmt.Errorf("retention log 410 check: %w", err)
	}
	if err := r.expectStatus410(ctx, func() error {
		_, e := r.client.ExportToTemp(ctx, sbx.ID, r.record.PodUID, SandboxExportRequest{Paths: []string{"workspace"}, Format: "tar+gzip"}, r.opts.OutDir)
		return e
	}); err != nil {
		return fmt.Errorf("retention export 410 check: %w", err)
	}
	return nil
}

func (r *SmokeRunner) matchesTermination(v SandboxView) bool {
	return v.ID == r.record.SandboxID && v.CreateKey == r.record.CreateKey &&
		v.PodUID != nil && *v.PodUID == r.record.PodUID && v.State == "terminated" &&
		v.TerminationReason != nil && *v.TerminationReason == "deleted_by_caller" && !v.ContentAvailable
}

func sameUpload(got, want SandboxUploadReceipt) bool {
	return got.SandboxID == want.SandboxID && got.UploadKey == want.UploadKey && got.Status == "committed" &&
		got.Mode == want.Mode && got.Target == want.Target && got.RequestFingerprint == want.RequestFingerprint &&
		got.ContentSHA256 == want.ContentSHA256
}

func fixtureForRun(runID string) fixtureSpec {
	return fixtureSpec{
		RunID:         runID,
		InputText:     "smoke-input-" + runID + "\n",
		BinaryPayload: []byte{0x00, 0x01, 0x02, 0xfe, 0xff, 0x41, 0x50},
		ReplacedText:  "replaced-initial-" + runID + "\n",
	}
}

// DeliverArtifacts fetches & validates stdout/stderr for both rounds and the
// multipart/mixed export, committing everything atomically to local disk.
// On any error, no DELETE is triggered and temporary files are removed.
func (r *SmokeRunner) DeliverArtifacts(ctx context.Context, sandboxID, podUID string, exec1, exec2 SandboxExecView, expectedMarker string) error {
	logChecks := []struct {
		name                              string
		execID                            string
		stream                            string
		contains                          string
		expectedRetained, expectedEmitted int64
		expectedTrunc                     bool
	}{
		{"exec1.stdout.log", exec1.ExecID, "stdout", "r1-stdout:" + expectedMarker, exec1.StdoutRetainedBytes, exec1.StdoutBytes, exec1.StdoutTruncated},
		{"exec1.stderr.log", exec1.ExecID, "stderr", "r1-stderr:" + expectedMarker, exec1.StderrRetainedBytes, exec1.StderrBytes, exec1.StderrTruncated},
		{"exec2.stdout.log", exec2.ExecID, "stdout", "r2-stdout:" + expectedMarker, exec2.StdoutRetainedBytes, exec2.StdoutBytes, exec2.StdoutTruncated},
		{"exec2.stderr.log", exec2.ExecID, "stderr", "r2-stderr:" + expectedMarker, exec2.StderrRetainedBytes, exec2.StderrBytes, exec2.StderrTruncated},
	}

	logPayloads := make(map[string][]byte, len(logChecks))
	for _, lc := range logChecks {
		if lc.expectedTrunc {
			return fmt.Errorf("%s unexpectedly truncated in terminal exec view", lc.name)
		}
		dl, err := r.client.FetchCompleteLogs(ctx, sandboxID, lc.execID, lc.stream, r.opts.LogSliceBytes)
		if err != nil {
			return fmt.Errorf("fetch %s: %w", lc.name, err)
		}
		if dl.TotalBytes != lc.expectedRetained || dl.EmittedBytes != lc.expectedEmitted {
			return fmt.Errorf("%s log counters disagree with terminal exec", lc.name)
		}
		want := lc.contains + "\n"
		if lc.name == "exec1.stdout.log" {
			want = "script-ok:r1\n" + want
		}
		if string(dl.Data) != want {
			return fmt.Errorf("unexpected log contents for %s", lc.name)
		}
		logPayloads[lc.name] = dl.Data
	}

	exp, err := r.client.ExportToTemp(ctx, sandboxID, podUID, SandboxExportRequest{
		Paths:   []string{"workspace"},
		Exclude: []string{"ignored"},
		Format:  "tar+gzip",
	}, r.opts.OutDir)
	if err != nil {
		return fmt.Errorf("export archive: %w", err)
	}
	cleanupArchive := true
	defer func() {
		if cleanupArchive && exp.ArchivePath != "" {
			_ = os.Remove(exp.ArchivePath)
		}
	}()

	verified, err := verifyExportArchive(exp.ArchivePath, exp.Manifest, 256*1024*1024)
	if err != nil {
		return fmt.Errorf("verify export archive: %w", err)
	}
	if err := verifyFixture(verified, exp.Manifest, fixtureForRun(r.record.RunID), expectedMarker); err != nil {
		return err
	}

	// Atomically commit logs, manifest, and archive to local disk.
	for name, data := range logPayloads {
		if err := r.opts.Committer.WriteAtomic(filepath.Join(r.opts.OutDir, name), data); err != nil {
			return fmt.Errorf("commit %s: %w", name, err)
		}
	}
	if err := r.opts.Committer.WriteAtomic(filepath.Join(r.opts.OutDir, "export-manifest.json"), exp.ManifestRaw); err != nil {
		return fmt.Errorf("commit export-manifest.json: %w", err)
	}
	if err := r.opts.Committer.CommitFile(exp.ArchivePath, filepath.Join(r.opts.OutDir, "export.tar.gz")); err != nil {
		return fmt.Errorf("commit export.tar.gz: %w", err)
	}
	cleanupArchive = false

	r.record.ExportSHA256 = exp.ArchiveSHA256
	r.record.ExportBytes = exp.ArchiveBytes
	r.record.ExportEntries = exp.Manifest.EntryCount
	return nil
}

// A proxy failure can follow successful acceptance. Record the ambiguity, never retry the write.
func (r *SmokeRunner) canRecover(operation string, err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.Status != http.StatusBadGateway && apiErr.Status != http.StatusGatewayTimeout && apiErr.Code != "SANDBOX_OPERATION_UNKNOWN" {
			return false
		}
		operation += " " + apiErr.Error()
	} else {
		operation += " transport or receipt error"
	}
	r.record.Recovered = append(r.record.Recovered, operation)
	return true
}

func (r *SmokeRunner) uploadWithRecovery(ctx context.Context, sandboxID, uploadKey, mode, target, contentType, contentSHA string, payload []byte) (SandboxUploadReceipt, int, error) {
	rec, status, err := r.client.Upload(ctx, sandboxID, uploadKey, mode, target, contentType, contentSHA, bytes.NewReader(payload), int64(len(payload)))
	if err == nil || !r.canRecover("upload", err) {
		return rec, status, err
	}
	for i := 0; i < 10; i++ {
		if ctx.Err() != nil {
			return rec, 0, err
		}
		got, gerr := r.client.GetUploadByKey(ctx, sandboxID, uploadKey)
		if gerr == nil {
			if got.Status == "committed" {
				return got, http.StatusOK, nil
			}
			if got.Status == "failed" {
				return got, 0, fmt.Errorf("recovered upload %s failed (errorCode=%v)", uploadKey, got.ErrorCode)
			}
		}
		select {
		case <-ctx.Done():
			return rec, 0, err
		case <-time.After(r.opts.PollInterval):
		}
	}
	return rec, 0, err
}

func (r *SmokeRunner) runExecAndWait(ctx context.Context, sandboxID, opKey string, req SandboxExecRequest) (SandboxExecView, error) {
	ev, _, _, err := r.client.CreateExec(ctx, sandboxID, opKey, req)
	if err != nil && r.canRecover("exec", err) {
		ev, err = r.client.GetExecByKey(ctx, sandboxID, opKey)
	}
	if err != nil {
		return ev, err
	}
	if ev.ExecID == "" || ev.SandboxID != sandboxID || ev.OpKey != opKey {
		return ev, errors.New("unexpected exec receipt")
	}
	id := ev.ExecID
	if opKey == r.record.Exec1Key {
		r.record.Exec1ID = id
	} else {
		r.record.Exec2ID = id
	}
	if err := r.saveCorrelation(); err != nil {
		return ev, fmt.Errorf("persist exec receipt: %w", err)
	}
	for {
		if ev.ExecID != id || ev.SandboxID != sandboxID || ev.OpKey != opKey {
			return ev, errors.New("exec identity changed while waiting")
		}
		switch ev.Status {
		case "succeeded", "failed", "timed_out", "cancelled", "not_started", "lost":
			return ev, nil
		}
		if err := ctx.Err(); err != nil {
			return ev, err
		}
		ev, err = r.client.GetExec(ctx, sandboxID, ev.ExecID, r.opts.WaitMs)
		if err != nil {
			return ev, err
		}
	}
}

func (r *SmokeRunner) waitForReady(ctx context.Context, sandboxID string) (SandboxView, error) {
	for {
		sbx, err := r.client.GetSandbox(ctx, sandboxID)
		if err != nil {
			return sbx, fmt.Errorf("poll sandbox ready: %w", err)
		}
		if sbx.State == "ready" {
			return sbx, nil
		}
		if sbx.State == "terminating" || sbx.State == "terminated" || sbx.State == "cancelled" {
			reason := ""
			if sbx.TerminationReason != nil {
				reason = *sbx.TerminationReason
			}
			return sbx, fmt.Errorf("sandbox entered %s before ready (reason=%s)", sbx.State, reason)
		}
		select {
		case <-ctx.Done():
			return sbx, fmt.Errorf("timed out waiting for sandbox ready (last state=%s): %w", sbx.State, ctx.Err())
		case <-time.After(r.opts.PollInterval):
		}
	}
}

func (r *SmokeRunner) waitForTerminated(ctx context.Context, sandboxID string) (SandboxView, error) {
	for {
		sbx, err := r.client.GetSandbox(ctx, sandboxID)
		if err != nil {
			return sbx, fmt.Errorf("poll sandbox terminated: %w", err)
		}
		if sbx.State == "terminated" || sbx.State == "cancelled" {
			return sbx, nil
		}
		select {
		case <-ctx.Done():
			return sbx, fmt.Errorf("timed out waiting for sandbox termination (last state=%s): %w", sbx.State, ctx.Err())
		case <-time.After(r.opts.PollInterval):
		}
	}
}

func (r *SmokeRunner) expectStatus410(ctx context.Context, fn func() error) error {
	_ = ctx
	err := fn()
	if err == nil {
		return errors.New("expected 410 SANDBOX_CONTENT_UNAVAILABLE, got success")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusGone || apiErr.Code != "SANDBOX_CONTENT_UNAVAILABLE" {
		return fmt.Errorf("expected 410 SANDBOX_CONTENT_UNAVAILABLE, got %v", err)
	}
	return nil
}

func randomHex(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
