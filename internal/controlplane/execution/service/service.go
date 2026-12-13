// Package service 实现 execution 的受理、幂等、取消、产物存取与保留清理（ADR 0020 决策 5/7）。
// 编排按持久化快照驱动一次 Pod 执行，不重签、不重建、不重跑。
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
	"log/slog"
	"os"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/lorelum/agent-platform/internal/controlplane/execution"
	"github.com/lorelum/agent-platform/internal/controlplane/execution/environment"
	"github.com/lorelum/agent-platform/internal/controlplane/execution/pod"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"net/http"
)

// 服务端固定限额与期限。受理校验通过的限额就是 #246 向网关登记的内容，因此只设上限、不做策略。
// 不做成配置：单调用方、单集群，改值走发布。
const (
	// StoreRoot 是产物卷在 CP 容器内的固定挂载点（独立 PVC，不与 SQLite 共用）。
	StoreRoot = "/var/lib/agent-platform/executions"

	MaxModels                 = 8
	MaxRequestsPerExecution   = 10000
	MaxConcurrentPerExecution = 8
	MaxActiveExecutions       = 4

	// StorageCapacityBytes 是输入包与产物的总容量；local-path 不强制 PVC 容量，由 CP 自己记账。
	StorageCapacityBytes = 8 << 30
	// ReservedArtifactBytes 是单个 execution 的产物预留：收集上限 32 MiB 文件加 tar/gzip/清单开销。
	ReservedArtifactBytes = 48 << 20

	// ArtifactRetention 与 RecordRetention 都自终止时刻起算；记录保留长于产物，幂等键随记录失效。
	ArtifactRetention = 24 * time.Hour
	RecordRetention   = 7 * 24 * time.Hour
)

// 受理与产物读取的拒绝码，HTTP 层原样作为错误码发出。
const (
	CodeProtocolNotAllowed       = "EXECUTION_PROTOCOL_NOT_ALLOWED"
	CodeModelNotAllowed          = "EXECUTION_MODEL_NOT_ALLOWED"
	CodeRequestLimitExceeded     = "EXECUTION_REQUEST_LIMIT_EXCEEDED"
	CodeConcurrencyLimitExceeded = "EXECUTION_CONCURRENCY_LIMIT_EXCEEDED"
	CodeInputInvalid             = "EXECUTION_INPUT_INVALID"
	CodeInputPathInvalid         = "EXECUTION_INPUT_PATH_INVALID"
	CodeInputTooManyEntries      = "EXECUTION_INPUT_TOO_MANY_ENTRIES"
	CodeInputTooLarge            = "EXECUTION_INPUT_TOO_LARGE"
	CodeArtifactNotReady         = "EXECUTION_ARTIFACT_NOT_READY"
	CodeArtifactUnavailable      = "EXECUTION_ARTIFACT_UNAVAILABLE"
	CodeArtifactExpired          = "EXECUTION_ARTIFACT_EXPIRED"
)

// 终止原因与产物不可用原因；基础设施失败与模型/任务失败分开。
var (
	terminationReasons = []string{"exited", "signaled", "oom_killed", "cancelled", "deadline_exceeded", "authorization_lost", "pod_lost", "create_failed"}
	cpOnlyReasons      = []string{"cancelled", "authorization_lost", "pod_lost", "create_failed"}
	artifactReasons    = []string{"collect_failed", "pod_lost", "deadline_exceeded", "cancelled", "authorization_lost", "create_failed"}
	protocols          = []string{"responses", "chat", "messages"}
	modelPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
)

// RejectError 是受理或读取时的明确拒绝，Code 可区分。
type RejectError struct{ Code, Msg string }

func (e *RejectError) Error() string { return e.Code + ": " + e.Msg }

func reject(code, format string, args ...any) error {
	return &RejectError{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Request 是启动请求里的受理字段；输入包另行传入。
type Request struct {
	execution.ExecutionCall
	Environment   string   `json:"environment"`
	Protocols     []string `json:"protocols"`
	Models        []string `json:"models"`
	MaxRequests   int      `json:"maxRequests"`
	MaxConcurrent int      `json:"maxConcurrent"`
}

type Service struct {
	store        Repository
	files        *FileStore
	environments *environment.Service
	adm          execution.ExecutionAdmission
	admission    chan struct{}
	mu           sync.Mutex
	writing      map[string]struct{}
	now          func() time.Time
	logger       *slog.Logger
	cpImage      string
	kube         execution.ExecutionOperator
	gateway      executionGateway
	podHTTP      *http.Client
}

func New(store Repository, files *FileStore, environments *environment.Service, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Service{store: store, files: files, environments: environments, now: time.Now, logger: logger, writing: map[string]struct{}{}, admission: make(chan struct{}, 1), podHTTP: &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		adm: execution.ExecutionAdmission{MaxActive: MaxActiveExecutions, CapacityBytes: StorageCapacityBytes}}
}

// InputArchiveLimit 是输入包请求体的字节上限，HTTP 层按它限读。
func InputArchiveLimit() int64 { return pod.DefaultInputLimits.MaxArchiveBytes }

// Accept 校验、幂等查找并登记一个 execution，输入包落盘。同键同内容返回已有记录
// （created=false，保留期内），同键不同内容返回 execution.ErrIdempotencyConflict。
func (s *Service) Accept(ctx context.Context, callerID, key string, req Request, tgz []byte) (e execution.Execution, created bool, err error) {
	if err := normalizeRequest(&req); err != nil {
		return e, false, err
	}
	if err := validateCallInput(req.ExecutionCall, tgz); err != nil {
		return e, false, err
	}
	sum := sha256.Sum256(tgz)
	inputSHA := hex.EncodeToString(sum[:])
	// 先查重放：已受理的请求不因环境之后失效而无法取回同一 execution。
	if existing, found, err := s.findReplay(ctx, callerID, key, req, inputSHA); err != nil {
		return e, false, err
	} else if found {
		return existing, false, nil
	}
	if s.environments == nil {
		return e, false, &environment.AdmissionError{Code: "ENVIRONMENT_ADMISSION_UNAVAILABLE", Err: errors.New("environment admission is not configured")}
	}
	env, runtimeImage, err := s.environments.Resolve(ctx, req.Environment)
	if errors.Is(err, apperr.ErrNotFound) {
		return e, false, &environment.AdmissionError{Code: "ENVIRONMENT_NOT_ADMITTED", Err: errors.New("environment is not registered")}
	}
	if err != nil {
		return e, false, err
	}

	hash, err := requestHash(req, inputSHA, execution.Execution{EnvironmentImage: env.Image, RuntimeImage: runtimeImage, CPImage: s.cpImage, Dependencies: env.Dependencies})
	if err != nil {
		return e, false, err
	}
	// 单 CP 内串行本地受理，避免单独记账未登记输入；registry 调用不持有该临界区。
	select {
	case s.admission <- struct{}{}:
		defer func() { <-s.admission }()
	case <-ctx.Done():
		return e, false, ctx.Err()
	}
	// Registry 解析期间可能已被同键请求抢先登记，容量检查前复查。
	if existing, found, err := s.findReplay(ctx, callerID, key, req, inputSHA); err != nil {
		return e, false, err
	} else if found {
		return existing, false, nil
	}
	if err := s.store.CheckExecutionAdmission(ctx, int64(len(tgz))+ReservedArtifactBytes, s.adm); err != nil {
		return e, false, err
	}
	id, err := newID()
	if err != nil {
		return e, false, err
	}
	release, ok := s.beginWrite(KindInput, id)
	if !ok {
		return e, false, fmt.Errorf("input write for %s already in progress: %w", id, apperr.ErrConflict)
	}
	defer release()
	n, _, err := s.files.Put(KindInput, id, bytes.NewReader(tgz), InputArchiveLimit())
	if err != nil {
		return e, false, err
	}
	e, created, err = s.store.AcceptExecution(ctx, execution.Execution{
		ID: id, CallerID: callerID, IdempotencyKey: key, RequestHash: hash,
		EnvironmentName: env.Name, EnvironmentImage: env.Image, RuntimeImage: runtimeImage,
		Protocols: req.Protocols, Models: req.Models, MaxRequests: req.MaxRequests, MaxConcurrent: req.MaxConcurrent,
		InputSHA256: inputSHA, InputBytes: n, ReservedArtifact: ReservedArtifactBytes,
		CreatedAt: execution.FormatTime(s.now()), Call: req.ExecutionCall, Dependencies: env.Dependencies, CPImage: s.cpImage,
	}, s.adm)
	if err != nil || !created {
		// 登记未成功（拒绝、冲突）或被并发的同键请求抢先：本次写下的输入不属于任何记录，立即回收。
		s.discard(KindInput, id)
	}
	if err != nil {
		return execution.Execution{}, false, err
	}
	return e, created, nil
}

// findReplay 按（调用方，键）查已登记记录：同内容返回它，不同内容返回 execution.ErrIdempotencyConflict。
func (s *Service) findReplay(ctx context.Context, callerID, key string, req Request, inputSHA string) (execution.Execution, bool, error) {
	existing, err := s.store.FindExecutionByKey(ctx, callerID, key)
	if errors.Is(err, apperr.ErrNotFound) {
		return existing, false, nil
	}
	if err != nil {
		return existing, false, err
	}
	hash, err := requestHash(req, inputSHA, existing)
	if err != nil {
		return existing, false, err
	}
	if existing.RequestHash != hash {
		return execution.Execution{}, false, execution.ErrIdempotencyConflict
	}
	return existing, true, nil
}

func (s *Service) discard(kind Kind, id string) {
	if err := s.files.Delete(kind, id); err != nil {
		s.logger.Error("discard execution file", "kind", kind, "id", id, "err", err)
	}
}

func normalizeRequest(r *Request) error {
	if r.TimeoutSeconds < 1 || r.TimeoutSeconds > 3600 {
		return reject(CodeInputInvalid, "timeoutSeconds must be between 1 and 3600")
	}
	r.Protocols, r.Models = sortedUnique(r.Protocols), sortedUnique(r.Models)
	if len(r.Protocols) == 0 {
		return reject(CodeProtocolNotAllowed, "at least one protocol is required")
	}
	for _, p := range r.Protocols {
		if !slices.Contains(protocols, p) {
			return reject(CodeProtocolNotAllowed, "protocol %q is not allowed", p)
		}
	}
	if len(r.Models) == 0 || len(r.Models) > MaxModels {
		return reject(CodeModelNotAllowed, "between 1 and %d models are required", MaxModels)
	}
	for _, m := range r.Models {
		if !modelPattern.MatchString(m) {
			return reject(CodeModelNotAllowed, "model name %q is not allowed", m)
		}
	}
	if r.MaxRequests < 1 || r.MaxRequests > MaxRequestsPerExecution {
		return reject(CodeRequestLimitExceeded, "maxRequests must be between 1 and %d", MaxRequestsPerExecution)
	}
	if r.MaxConcurrent < 1 || r.MaxConcurrent > MaxConcurrentPerExecution {
		return reject(CodeConcurrencyLimitExceeded, "maxConcurrent must be between 1 and %d", MaxConcurrentPerExecution)
	}
	if !slices.Contains(r.Protocols, r.Protocol) {
		return reject(CodeProtocolNotAllowed, "protocol must belong to protocols")
	}
	if !slices.Contains(r.Models, r.Model) {
		return reject(CodeModelNotAllowed, "model must belong to models")
	}
	return nil
}

func sortedUnique(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

// validateInput 复用 Pod 内 inputs 的校验遍；路径、数量、大小各有可区分的错误码。
func validateInput(tgz []byte, visitFile func(string)) error {
	lim := pod.DefaultInputLimits
	if int64(len(tgz)) > lim.MaxArchiveBytes {
		return reject(CodeInputTooLarge, "input archive exceeds %d bytes", lim.MaxArchiveBytes)
	}
	err := pod.ValidateInputs(tgz, lim, visitFile)
	var rej *pod.RejectError
	if err == nil || !errors.As(err, &rej) {
		return err
	}
	code := CodeInputInvalid
	switch rej.Code {
	case "path_escape", "top_dir_not_allowed", "path_too_long", "path_too_deep", "duplicate_path":
		code = CodeInputPathInvalid
	case "too_many_entries":
		code = CodeInputTooManyEntries
	case "entry_too_large", "expanded_too_large":
		code = CodeInputTooLarge
	}
	return &RejectError{Code: code, Msg: rej.Error()}
}

func requestHash(r Request, inputSHA string, e execution.Execution) (string, error) {
	canonical, err := json.Marshal(struct {
		Request
		InputSHA256      string                          `json:"inputSha256"`
		EnvironmentImage string                          `json:"environmentImage"`
		RuntimeImage     string                          `json:"runtimeImage"`
		CPImage          string                          `json:"cpImage"`
		Dependencies     []environment.DependencyMapping `json:"dependencies"`
	}{r, inputSHA, e.EnvironmentImage, e.RuntimeImage, e.CPImage, e.Dependencies})
	if err != nil {
		return "", fmt.Errorf("canonicalize execution request: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

func newID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate execution id: %w", err)
	}
	return "exe-" + hex.EncodeToString(b[:]), nil
}

// Get 返回属于该调用方的 execution。
func (s *Service) Get(ctx context.Context, callerID, id string) (execution.Execution, error) {
	return s.store.GetExecution(ctx, callerID, id)
}

// Cancel records a durable intent. Only reconcile may seal a termination fact after resource verification.
func (s *Service) Cancel(ctx context.Context, callerID, id string) (execution.Execution, error) {
	return s.store.RequestExecutionCancel(ctx, callerID, id, execution.FormatTime(s.now()))
}

// Terminate 写入终止事实（调用方：取消、#246 的 reconcile）。At 为空时取当前时间。
// 事实一经写入不再改写；applied=false 表示已有终止事实，返回的是它。
func (s *Service) Terminate(ctx context.Context, id string, t execution.Termination, artifactReason string) (execution.Execution, bool, error) {
	if !slices.Contains(terminationReasons, t.Reason) {
		return execution.Execution{}, false, fmt.Errorf("unknown termination reason %q: %w", t.Reason, apperr.ErrInvalid)
	}
	if slices.Contains(cpOnlyReasons, t.Reason) && t.Source != "cp" {
		return execution.Execution{}, false, fmt.Errorf("termination reason %q must come from cp: %w", t.Reason, apperr.ErrInvalid)
	}
	if artifactReason != "" && !slices.Contains(artifactReasons, artifactReason) {
		return execution.Execution{}, false, fmt.Errorf("unknown artifact reason %q: %w", artifactReason, apperr.ErrInvalid)
	}
	if t.At == "" {
		t.At = execution.FormatTime(s.now())
	}
	return s.store.TerminateExecution(ctx, id, t, artifactReason)
}

// PutArtifact 写入产物并标记可用；收集已有结论（或记录不存在）时回收本次写入的文件并返回错误。
// 写入失败（含超出预留）不改变记账：预留保持到收集得出结论。
func (s *Service) PutArtifact(ctx context.Context, id string, r io.Reader) error {
	release, ok := s.beginWrite(KindArtifact, id)
	if !ok {
		return fmt.Errorf("artifact write for %s already in progress: %w", id, apperr.ErrConflict)
	}
	defer release()
	n, sum, err := s.files.Put(KindArtifact, id, r, ReservedArtifactBytes)
	if err != nil {
		return err
	}
	if err := s.store.SetExecutionArtifact(ctx, id, n, sum); err != nil {
		s.discard(KindArtifact, id)
		return err
	}
	return nil
}

// FailArtifact 记录收集失败等导致无产物的原因，释放产物预留。
func (s *Service) FailArtifact(ctx context.Context, id, reason string) error {
	if !slices.Contains(artifactReasons, reason) {
		return fmt.Errorf("unknown artifact reason %q: %w", reason, apperr.ErrInvalid)
	}
	return s.store.FailExecutionArtifact(ctx, id, reason)
}

// OpenArtifact 取回产物。不可用时给出可区分的拒绝；不触发任何重跑。
func (s *Service) OpenArtifact(ctx context.Context, callerID, id string) (*os.File, execution.Execution, error) {
	e, err := s.store.GetExecution(ctx, callerID, id)
	if err != nil {
		return nil, e, err
	}
	switch {
	case e.Artifact.State == execution.ArtifactExpired:
		return nil, e, reject(CodeArtifactExpired, "artifact expired after %s", ArtifactRetention)
	case e.Artifact.State == execution.ArtifactUnavailable && e.Artifact.Reason == execution.ArtifactNotCollected:
		return nil, e, reject(CodeArtifactNotReady, "artifact has not been collected")
	case e.Artifact.State == execution.ArtifactUnavailable:
		return nil, e, reject(CodeArtifactUnavailable, "artifact unavailable: %s", e.Artifact.Reason)
	}
	f, err := s.files.Open(KindArtifact, id)
	return f, e, err
}

// Cleanup 按两个独立期限清理：先删过产物期限的输入与产物文件并释放记账，
// 再删过记录期限且已不持有文件的记录。文件删除失败的记录保持原样，下次重试。
func (s *Service) Cleanup(ctx context.Context) error {
	now := s.now()
	// 先结束到期仍无收集结论的记录（释放预留），之后迟到的 PutArtifact 因条件更新落败并回收自己的文件。
	if _, err := s.store.FinalizeUncollectedArtifacts(ctx, execution.FormatTime(now.Add(-ArtifactRetention))); err != nil {
		return err
	}
	due, err := s.store.ListExecutionsPastArtifactRetention(ctx, execution.FormatTime(now.Add(-ArtifactRetention)))
	if err != nil {
		return err
	}
	var errs []error
	for _, f := range due {
		if err := s.removeFiles(f); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := s.store.MarkExecutionFilesRemoved(ctx, f.ID); err != nil {
			errs = append(errs, err)
		}
	}
	if _, err := s.store.DeleteExecutionsPastRecordRetention(ctx, execution.FormatTime(now.Add(-RecordRetention))); err != nil {
		errs = append(errs, err)
	}
	if err := s.reclaimOrphans(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Recover 在提供执行服务之前同步运行：此时没有任何活跃写入者，所有没有 DB 引用的输入/产物文件
// 都是崩溃残留，直接删除（与文件年龄无关），使磁盘字节与 DB 记账一致。失败即启动失败。
func (s *Service) Recover(ctx context.Context) error { return s.reclaimOrphans(ctx) }

// beginWrite 原子登记一次进行中的写入（落盘到 DB 登记/标记之间）。同 kind/id 已有写入者时拒绝（ok=false），
// 因此只有登记成功的写入者持有保护并负责释放；失败的重复写入者不会碰别人的登记。
// 运行期清理跳过已登记的文件；其余无 DB 引用的文件才是残留。
func (s *Service) beginWrite(kind Kind, id string) (release func(), ok bool) {
	k := string(kind) + "/" + id
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.writing[k]; busy {
		return nil, false
	}
	s.writing[k] = struct{}{}
	return func() {
		s.mu.Lock()
		delete(s.writing, k)
		s.mu.Unlock()
	}, true
}

func (s *Service) isWriting(kind Kind, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.writing[string(kind)+"/"+id]
	return ok
}

func (s *Service) reclaimOrphans(ctx context.Context) error {
	var errs []error
	for _, kind := range []Kind{KindInput, KindArtifact} {
		entries, err := s.files.List(kind)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, id := range entries {
			if s.isWriting(kind, id) {
				continue
			}
			input, artifact, err := s.store.ExecutionFileRefs(ctx, id)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if kind == KindInput && !input || kind == KindArtifact && !artifact {
				errs = append(errs, s.files.Delete(kind, id))
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Service) removeFiles(f execution.ExecutionFiles) error {
	var errs []error
	if f.InputPresent {
		errs = append(errs, s.files.Delete(KindInput, f.ID))
	}
	if f.ArtifactAvailable {
		errs = append(errs, s.files.Delete(KindArtifact, f.ID))
	}
	return errors.Join(errs...)
}

// RunCleanup 周期清理直到 ctx 结束。
func (s *Service) RunCleanup(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := s.Cleanup(ctx); err != nil && ctx.Err() == nil {
			s.logger.Error("execution cleanup", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
