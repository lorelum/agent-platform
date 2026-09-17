// Package storage 持久化控制面元数据（SQLite，modernc 纯 Go 无 cgo）。
//
// DB 保存控制面期望态与登记信息，Kubernetes 保存实际运行态；任务队列由
// internal/taskqueue 独立管理。SQLite 按单副本/单写者使用，迁移由 goose 执行。
package storage

import (
	"context"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/pressly/goose/v3"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var (
	ErrNotFound = errors.New("storage: not found")
	ErrConflict = errors.New("storage: conflict")
	ErrInvalid  = errors.New("storage: invalid")
	ErrLimit    = errors.New("storage: limit reached")
)

const (
	FailureReasonImagePullBackoff   = "image_pull_backoff"
	FailureReasonQuotaExceeded      = "quota_exceeded"
	FailureReasonPVCConflict        = "pvc_conflict"
	FailureReasonReadyTimeout       = "ready_timeout"
	FailureReasonObjectMissing      = "object_missing"
	FailureReasonSpecDrift          = "spec_drift"
	FailureReasonRuntimeUnavailable = "runtime_unavailable"
	FailureReasonProvisionFailed    = "provision_failed"
)

// RetryableFailureReasons 可重试失败原因唯一真源：reconciler 的判定
// （retryableFailureReason）与 RetryFailedContainer 的 CAS 共用。live 事故
// 2026-09-16：两处白名单脱节（ready_timeout 只在 reconciler 侧），重试循环
// 每轮判定可重试、CAS 0 行命中后静默返回，容器永久 failed。
var RetryableFailureReasons = []string{
	FailureReasonImagePullBackoff,
	FailureReasonQuotaExceeded,
	FailureReasonPVCConflict,
	FailureReasonProvisionFailed,
	FailureReasonRuntimeUnavailable,
	FailureReasonReadyTimeout,
}

var validFailureReasons = map[string]struct{}{
	FailureReasonImagePullBackoff:   {},
	FailureReasonQuotaExceeded:      {},
	FailureReasonPVCConflict:        {},
	FailureReasonReadyTimeout:       {},
	FailureReasonObjectMissing:      {},
	FailureReasonSpecDrift:          {},
	FailureReasonRuntimeUnavailable: {},
	FailureReasonProvisionFailed:    {},
}

const (
	maxJSONBytes             = 64 << 10
	DefaultContainerPageSize = 50
	MaxContainerPageSize     = 100
)

var sensitiveJSONKeys = map[string]struct{}{
	"api_key": {}, "apikey": {}, "secret": {}, "token": {},
	"password": {}, "authorization": {}, "base_url": {}, "bearer": {},
	"credential": {}, "credentials": {}, "key": {}, "private_key": {},
	"client_secret": {}, "access_token": {}, "refresh_token": {},
	"secret_key": {}, "api_secret": {},
}

var sensitiveURLQueryKeys = map[string]struct{}{
	"key": {}, "api_key": {}, "apikey": {}, "secret": {}, "token": {},
	"password": {}, "authorization": {}, "bearer": {},
	"credential": {}, "credentials": {}, "access_token": {},
	"refresh_token": {}, "client_secret": {},
}

var credentialValuePrefixes = []string{
	"sk-", "sk_", "ghp_", "github_pat_", "glpat-", "xoxb-", "xoxp-",
	"xoxa-", "xoxr-", "aiza", "akia", "asia", "hf_", "npm_", "pypi-",
}

// Store 控制面元数据存储。
type Store struct{ db *sql.DB }

// Open 打开（或创建）SQLite 存储并运行迁移。
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("goose dialect: %w", err)
	}
	if err := goose.Up(db, "migrations"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("goose up: %w", err)
	}
	return &Store{db: db}, nil
}

// Close 关闭存储。
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Ping 健康检查。
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// Container 是控制面登记的 worker 容器及其期望态。
type Container struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Framework         string `json:"framework"`
	Status            string `json:"status"`
	FailureReason     string `json:"failure_reason,omitempty"`
	ResourcesJSON     string `json:"resources_json,omitempty"`
	CatalogProfileID  string `json:"catalog_profile_id,omitempty"`
	ConfigJSON        string `json:"config_json,omitempty"`
	DesiredRevision   int64  `json:"desired_revision"`
	K8sRefsJSON       string `json:"k8s_refs_json,omitempty"`
	IdempotencyKey    string `json:"-"`
	CreateRequestHash string `json:"-"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
}

// K8sRefs 是 Kubernetes 实态资源引用快照。v1 迁移产物为 partial refs。
type K8sRefs struct {
	Deployment string   `json:"deployment,omitempty"`
	Service    string   `json:"service,omitempty"`
	PVCs       []string `json:"pvcs,omitempty"`
	ConfigMap  string   `json:"configMap,omitempty"`
	SecretRefs []string `json:"secretRefs,omitempty"`
	Complete   bool     `json:"complete"`
	Source     string   `json:"source,omitempty"`
}

// DesiredConfig 是可演进的 L3 非密钥 JSON。
type DesiredConfig = json.RawMessage

// IdlePolicy 是容器生命周期的期望策略；未设置时读取 API 返回默认值。
type IdlePolicy struct {
	Exempt         bool `json:"exempt"`
	IdleForMinutes int  `json:"idleForMinutes"`
}

const DefaultIdleForMinutes = 30

func DefaultIdlePolicy() IdlePolicy { return IdlePolicy{IdleForMinutes: DefaultIdleForMinutes} }

func validateIdlePolicy(policy IdlePolicy) error {
	if policy.IdleForMinutes < 1 {
		return fmt.Errorf("%w: idleForMinutes must be at least 1", ErrInvalid)
	}
	return nil
}

func (s *Store) GetIdlePolicy(ctx context.Context, id string) (IdlePolicy, error) {
	var raw sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT idle_policy_json FROM containers WHERE id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return IdlePolicy{}, fmt.Errorf("get idle policy %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return IdlePolicy{}, fmt.Errorf("get idle policy %s: %w", id, err)
	}
	if !raw.Valid || raw.String == "" {
		return DefaultIdlePolicy(), nil
	}
	var policy IdlePolicy
	if err := json.Unmarshal([]byte(raw.String), &policy); err != nil {
		return IdlePolicy{}, fmt.Errorf("decode idle policy %s: %w", id, err)
	}
	if err := validateIdlePolicy(policy); err != nil {
		return IdlePolicy{}, fmt.Errorf("decode idle policy %s: %w", id, err)
	}
	return policy, nil
}

// GetIdlePolicyConfigured 区分「配置了」与「未配置」（#117 idle 评估器）：
// configured=false（列 NULL/空）= **自动释放关闭**——GetIdlePolicy 对 NULL 返回
// 默认 30min 只是 HTTP 展示的缺省建议值，评估器绝不能把它当启用，否则全部
// 存量容器会在 30 分钟后被回收（与「默认 off」拍板冲突）。
func (s *Store) GetIdlePolicyConfigured(ctx context.Context, id string) (policy IdlePolicy, configured bool, err error) {
	var raw sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT idle_policy_json FROM containers WHERE id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return IdlePolicy{}, false, fmt.Errorf("get idle policy %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return IdlePolicy{}, false, fmt.Errorf("get idle policy %s: %w", id, err)
	}
	if !raw.Valid || raw.String == "" {
		return IdlePolicy{}, false, nil
	}
	if err := json.Unmarshal([]byte(raw.String), &policy); err != nil {
		return IdlePolicy{}, false, fmt.Errorf("decode idle policy %s: %w", id, err)
	}
	if err := validateIdlePolicy(policy); err != nil {
		return IdlePolicy{}, false, fmt.Errorf("decode idle policy %s: %w", id, err)
	}
	return policy, true, nil
}

func (s *Store) SetIdlePolicy(ctx context.Context, id string, policy IdlePolicy) error {
	if err := validateIdlePolicy(policy); err != nil {
		return err
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		return fmt.Errorf("marshal idle policy: %w", err)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE containers SET idle_policy_json = ?, updated_at = datetime('now') WHERE id = ?`, string(raw), id)
	if err != nil {
		return fmt.Errorf("set idle policy: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set idle policy rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set idle policy %s: %w", id, ErrNotFound)
	}
	return nil
}

// ResourceSpec 是 resources_json 的固定形状 allowlist。
type ResourceSpec struct {
	Requests ResourceValues `json:"requests,omitempty"`
	Limits   ResourceValues `json:"limits,omitempty"`
}

type ResourceValues struct {
	CPU    string `json:"cpu,omitempty"`
	Memory string `json:"memory,omitempty"`
}

// CatalogProfile 是目录配置模板。
type CatalogProfile struct {
	ID        string `json:"id"`
	Framework string `json:"framework"`
	Name      string `json:"name"`
	DataJSON  string `json:"data_json"`
	UpdatedAt string `json:"updated_at"`
	// UpstreamAlias 引用网关 Secret 的预置上游组（ADR 0010）；空串 = 未关联。
	// 只存名字，凭据始终只在 Secret。
	UpstreamAlias string `json:"upstream_alias"`
}

// AuditLog 是追加式审计事件。
type AuditLog struct {
	ID         string `json:"id"`
	Who        string `json:"who"`
	Action     string `json:"action"`
	Target     string `json:"target"`
	DetailJSON string `json:"detail_json,omitempty"`
	CreatedAt  string `json:"created_at"`
}

// Session 是控制面会话登记。
type Session struct {
	ID          string `json:"id"`
	ContainerID string `json:"container_id"`
	ThreadID    string `json:"thread_id,omitempty"`
	Status      string `json:"status"`
	Model       string `json:"model,omitempty"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	ClosedAt    string `json:"closed_at,omitempty"`
}

// ParseDesiredConfig 校验可演进的期望配置 JSON，拒绝语法错误和敏感字段。
func ParseDesiredConfig(raw []byte) (DesiredConfig, error) {
	if err := validateJSONContent(raw); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return append(DesiredConfig(nil), raw...), nil
}

// ParseResourceSpec 严格解析资源配置，拒绝未知字段和敏感字段。
func ParseResourceSpec(raw []byte) (ResourceSpec, error) {
	if err := validateJSONContent(raw); err != nil {
		return ResourceSpec{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	var spec ResourceSpec
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return ResourceSpec{}, fmt.Errorf("decode resource spec: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return ResourceSpec{}, err
	}
	return spec, nil
}

func ensureJSONEOF(dec *json.Decoder) error {
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("storage: JSON contains multiple values")
		}
		return fmt.Errorf("storage: invalid trailing JSON: %w", err)
	}
	return nil
}

// validateJSONContent 校验 JSON 语法、大小和 Secret 防线。键名仍只做完整匹配，
// 不做子串或下划线分词匹配；值级检查只拦截可识别的凭据载荷。
func validateJSONContent(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	if len(raw) > maxJSONBytes {
		return fmt.Errorf("storage: JSON exceeds %d bytes", maxJSONBytes)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return fmt.Errorf("storage: invalid JSON: %w", err)
	}
	if err := ensureJSONEOF(dec); err != nil {
		return err
	}
	return validateJSONValue(value, "$")
}

func normalizeJSONKey(key string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(key), "-", "_"))
}

func validateJSONValue(value any, path string) error {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if _, forbidden := sensitiveJSONKeys[normalizeJSONKey(key)]; forbidden {
				return fmt.Errorf("storage: sensitive JSON key %q at %s", key, path)
			}
			if err := validateJSONValue(child, path+"."+key); err != nil {
				return err
			}
		}
	case string:
		if err := validateCredentialValue(v, path); err != nil {
			return err
		}
	case []any:
		for i, child := range v {
			if err := validateJSONValue(child, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateCredentialValue(value, path string) error {
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "bearer ") || strings.HasPrefix(lower, "basic ") {
		return fmt.Errorf("storage: credential-like JSON value at %s", path)
	}
	for _, prefix := range credentialValuePrefixes {
		if strings.HasPrefix(lower, prefix) {
			return fmt.Errorf("storage: credential-like JSON value at %s", path)
		}
	}
	u, err := url.Parse(trimmed)
	if err == nil && u.IsAbs() {
		for key := range u.Query() {
			if _, forbidden := sensitiveURLQueryKeys[normalizeJSONKey(key)]; forbidden {
				return fmt.Errorf("storage: credential-like URL query key %q at %s", key, path)
			}
		}
	}
	return nil
}

type rowScanner interface{ Scan(...any) error }
type queryer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func scanContainer(row rowScanner) (Container, error) {
	var c Container
	var resources, profile, config, refs, idem, hash, failureReason sql.NullString
	if err := row.Scan(&c.ID, &c.Name, &c.Framework, &c.Status, &failureReason, &resources, &profile, &config, &c.DesiredRevision, &refs, &idem, &hash, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return Container{}, err
	}
	c.FailureReason = failureReason.String
	c.ResourcesJSON, c.CatalogProfileID, c.ConfigJSON, c.K8sRefsJSON = resources.String, profile.String, config.String, refs.String
	c.IdempotencyKey, c.CreateRequestHash = idem.String, hash.String
	return c, nil
}

const containerSelect = `SELECT id, name, framework, status, failure_reason, resources_json, catalog_profile_id,
    config_json, desired_revision, k8s_refs_json, idempotency_key, create_request_hash, created_at, updated_at FROM containers`

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func validateResourcesJSON(raw string) error {
	if raw == "" {
		return nil
	}
	if _, err := ParseResourceSpec([]byte(raw)); err != nil {
		return fmt.Errorf("validate resources: %w", err)
	}
	return nil
}
func validateContainerStatus(status string) error {
	// deleting/failed are lifecycle vocabulary reserved for M2-e; a1 stores
	// them defensively but does not implement their transition rules.
	switch status {
	case "creating", "running", "released", "deleting", "failed":
		return nil
	default:
		return fmt.Errorf("storage: invalid container status %q", status)
	}
}
func mapStorageError(op string, err error) error {
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "unique constraint") || strings.Contains(lower, "constraint failed") {
		return fmt.Errorf("%s: %w", op, ErrConflict)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func validateFailureReason(status, reason string) error {
	if status != "failed" {
		if reason != "" {
			return fmt.Errorf("storage: failure reason only valid for failed status")
		}
		return nil
	}
	if reason == "" {
		return fmt.Errorf("storage: failed status requires failure reason")
	}
	if _, ok := validFailureReasons[reason]; !ok {
		return fmt.Errorf("storage: invalid failure reason %q", reason)
	}
	return nil
}

// CreateContainer 创建容器登记。
func (s *Store) CreateContainer(ctx context.Context, c *Container) error {
	if c == nil {
		return errors.New("storage: nil container")
	}
	if c.Status == "" {
		c.Status = "creating"
	}
	if err := validateContainerStatus(c.Status); err != nil {
		return err
	}
	if c.Status == "failed" && c.FailureReason == "" {
		c.FailureReason = FailureReasonProvisionFailed
	}
	if err := validateFailureReason(c.Status, c.FailureReason); err != nil {
		return err
	}
	if err := validateResourcesJSON(c.ResourcesJSON); err != nil {
		return err
	}
	if err := validateJSONContent([]byte(c.ConfigJSON)); err != nil {
		return fmt.Errorf("validate container config: %w", err)
	}
	if err := validateJSONContent([]byte(c.K8sRefsJSON)); err != nil {
		return fmt.Errorf("validate k8s refs: %w", err)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO containers
        (id, name, framework, status, failure_reason, resources_json, catalog_profile_id, config_json, desired_revision, k8s_refs_json)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, c.ID, c.Name, c.Framework, c.Status, nullableString(c.FailureReason), nullableString(c.ResourcesJSON), nullableString(c.CatalogProfileID), nullableString(c.ConfigJSON), c.DesiredRevision, nullableString(c.K8sRefsJSON))
	if err != nil {
		return mapStorageError("create container", err)
	}
	return nil
}

// CreateContainerIdempotent 原子登记容器并持久化 Idempotency-Key 关系。
// 返回 existing=true 表示这是同一请求的幂等重放。maxActive <= 0 表示不限制。
func (s *Store) CreateContainerIdempotent(ctx context.Context, c *Container, idempotencyKey, requestHash string, maxActive int) (existing Container, replay bool, err error) {
	if c == nil {
		return Container{}, false, errors.New("storage: nil container")
	}
	if c.Status == "" {
		c.Status = "creating"
	}
	if c.Status != "creating" {
		return Container{}, false, fmt.Errorf("storage: create container status must be creating")
	}
	if err := validateFailureReason(c.Status, c.FailureReason); err != nil {
		return Container{}, false, err
	}
	if err := validateResourcesJSON(c.ResourcesJSON); err != nil {
		return Container{}, false, err
	}
	if err := validateJSONContent([]byte(c.ConfigJSON)); err != nil {
		return Container{}, false, fmt.Errorf("validate container config: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Container{}, false, fmt.Errorf("begin create container: %w", err)
	}
	defer tx.Rollback()
	if idempotencyKey != "" {
		var stored Container
		var resources, profile, config, refs, key, hash, failureReason sql.NullString
		row := tx.QueryRowContext(ctx, containerSelect+` WHERE idempotency_key = ?`, idempotencyKey)
		if scanErr := row.Scan(&stored.ID, &stored.Name, &stored.Framework, &stored.Status, &failureReason, &resources, &profile, &config, &stored.DesiredRevision, &refs, &key, &hash, &stored.CreatedAt, &stored.UpdatedAt); scanErr == nil {
			stored.FailureReason = failureReason.String
			stored.ResourcesJSON, stored.CatalogProfileID, stored.ConfigJSON, stored.K8sRefsJSON = resources.String, profile.String, config.String, refs.String
			stored.IdempotencyKey, stored.CreateRequestHash = key.String, hash.String
			if stored.CreateRequestHash != requestHash {
				return Container{}, false, fmt.Errorf("idempotency key reused with different request: %w", ErrConflict)
			}
			return stored, true, nil
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return Container{}, false, fmt.Errorf("lookup idempotency key: %w", scanErr)
		}
	}
	if maxActive > 0 {
		var count int
		// 配额只数占真实容量的状态：deleting 墓碑（ADR 0006 永久留痕，集群对象
		// 已删零占用）与 released（已缩容）不占位——含墓碑会让历史 purge 永久
		// 侵蚀配额（#134 live 事故：2 活 + 8 墓碑触顶 409）。
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM containers WHERE status NOT IN ('released', 'deleting')`).Scan(&count); err != nil {
			return Container{}, false, fmt.Errorf("count active containers: %w", err)
		}
		if count >= maxActive {
			return Container{}, false, fmt.Errorf("active container limit %d reached: %w", maxActive, ErrLimit)
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO containers
        (id, name, framework, status, failure_reason, resources_json, catalog_profile_id, config_json, desired_revision, k8s_refs_json, idempotency_key, create_request_hash)
        VALUES (?, ?, ?, 'creating', NULL, ?, ?, ?, ?, ?, ?, ?)`, c.ID, c.Name, c.Framework, nullableString(c.ResourcesJSON), nullableString(c.CatalogProfileID), nullableString(c.ConfigJSON), c.DesiredRevision, nullableString(c.K8sRefsJSON), nullableString(idempotencyKey), nullableString(requestHash))
	if err != nil {
		_ = tx.Rollback()
		// 并发请求可能在本次事务检查之后先写入同一 key；
		// 重新读取并按 hash 判断，避免把正常重放误报为普通冲突。
		if idempotencyKey != "" {
			if stored, lookupErr := s.GetContainerByIdempotencyKey(ctx, idempotencyKey); lookupErr == nil {
				if stored.CreateRequestHash == requestHash {
					return stored, true, nil
				}
				return Container{}, false, fmt.Errorf("idempotency key reused with different request: %w", ErrConflict)
			}
		}
		return Container{}, false, mapStorageError("create container", err)
	}
	if err := tx.Commit(); err != nil {
		return Container{}, false, fmt.Errorf("commit create container: %w", err)
	}
	return *c, false, nil
}

// GetContainerByIdempotencyKey 按持久化幂等键查找容器。
func (s *Store) GetContainerByIdempotencyKey(ctx context.Context, key string) (Container, error) {
	if key == "" {
		return Container{}, fmt.Errorf("idempotency key is empty: %w", ErrInvalid)
	}
	var c Container
	var resources, profile, config, refs, idem, hash, failureReason sql.NullString
	err := s.db.QueryRowContext(ctx, containerSelect+` WHERE idempotency_key = ?`, key).Scan(&c.ID, &c.Name, &c.Framework, &c.Status, &failureReason, &resources, &profile, &config, &c.DesiredRevision, &refs, &idem, &hash, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Container{}, fmt.Errorf("get idempotent container: %w", ErrNotFound)
	}
	if err != nil {
		return Container{}, fmt.Errorf("get idempotent container: %w", err)
	}
	c.FailureReason = failureReason.String
	c.ResourcesJSON, c.CatalogProfileID, c.ConfigJSON, c.K8sRefsJSON = resources.String, profile.String, config.String, refs.String
	c.IdempotencyKey, c.CreateRequestHash = idem.String, hash.String
	return c, nil
}

// MarkCreatingFailed 将进程重启时遗留的创建中记录收敛到 failed。
func (s *Store) MarkCreatingFailed(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE containers SET status = 'failed', failure_reason = 'provision_failed', updated_at = datetime('now') WHERE status = 'creating'`)
	if err != nil {
		return 0, fmt.Errorf("mark creating failed: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mark creating failed rows affected: %w", err)
	}
	return n, nil
}

// EnsureContainer 仅对同 id 且 name/framework 一致的调用幂等。
func (s *Store) EnsureContainer(ctx context.Context, id, name, framework string) error {
	existing, err := s.GetContainer(ctx, id)
	if err == nil {
		if existing.Name == name && existing.Framework == framework {
			return nil
		}
		return fmt.Errorf("ensure container %s: %w", id, ErrConflict)
	}
	if !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("ensure container lookup: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO containers (id, name, framework, status) VALUES (?, ?, ?, 'creating')`, id, name, framework)
	if err != nil {
		return mapStorageError("ensure container", err)
	}
	return nil
}

// GetContainer 获取容器。
func (s *Store) GetContainer(ctx context.Context, id string) (Container, error) {
	c, err := scanContainer(s.db.QueryRowContext(ctx, containerSelect+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Container{}, fmt.Errorf("get container %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Container{}, fmt.Errorf("get container %s: %w", id, err)
	}
	return c, nil
}

// ListContainers 列出容器。
func (s *Store) ListContainers(ctx context.Context) ([]Container, error) {
	rows, err := s.db.QueryContext(ctx, containerSelect+` ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	defer rows.Close()
	result := make([]Container, 0)
	for rows.Next() {
		c, err := scanContainer(rows)
		if err != nil {
			return nil, fmt.Errorf("scan container: %w", err)
		}
		result = append(result, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list containers rows: %w", err)
	}
	return result, nil
}

type ContainerPage struct {
	Items         []Container
	NextPageToken string
}

type containerCursor struct {
	CreatedAt string `json:"created_at"`
	ID        string `json:"id"`
}

func encodeContainerCursor(cursor containerCursor) (string, error) {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return "", fmt.Errorf("encode container cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeContainerCursor(token string) (containerCursor, error) {
	if token == "" {
		return containerCursor{}, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return containerCursor{}, fmt.Errorf("%w: invalid container page token", ErrInvalid)
	}
	var cursor containerCursor
	if err := json.Unmarshal(raw, &cursor); err != nil || cursor.CreatedAt == "" || cursor.ID == "" {
		return containerCursor{}, fmt.Errorf("%w: invalid container page token", ErrInvalid)
	}
	return cursor, nil
}

// ListContainersPage 按 created_at,id 稳定排序返回容器分页。
func (s *Store) ListContainersPage(ctx context.Context, pageToken string, pageSize int) (ContainerPage, error) {
	if pageSize == 0 {
		pageSize = DefaultContainerPageSize
	}
	if pageSize < 1 || pageSize > MaxContainerPageSize {
		return ContainerPage{}, fmt.Errorf("%w: page size must be between 1 and %d", ErrInvalid, MaxContainerPageSize)
	}
	cursor, err := decodeContainerCursor(pageToken)
	if err != nil {
		return ContainerPage{}, err
	}
	query := containerSelect + ` ORDER BY created_at, id LIMIT ?`
	args := []any{pageSize + 1}
	if cursor.CreatedAt != "" {
		query = containerSelect + ` WHERE (created_at > ? OR (created_at = ? AND id > ?)) ORDER BY created_at, id LIMIT ?`
		args = []any{cursor.CreatedAt, cursor.CreatedAt, cursor.ID, pageSize + 1}
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return ContainerPage{}, fmt.Errorf("list containers page: %w", err)
	}
	defer rows.Close()
	items := make([]Container, 0, pageSize)
	for rows.Next() {
		c, err := scanContainer(rows)
		if err != nil {
			return ContainerPage{}, fmt.Errorf("scan container page: %w", err)
		}
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		return ContainerPage{}, fmt.Errorf("list containers page rows: %w", err)
	}
	page := ContainerPage{Items: items}
	if len(items) > pageSize {
		last := items[pageSize-1]
		page.Items = items[:pageSize]
		page.NextPageToken, err = encodeContainerCursor(containerCursor{CreatedAt: last.CreatedAt, ID: last.ID})
		if err != nil {
			return ContainerPage{}, err
		}
	}
	return page, nil
}

// SetContainerStatus 更新容器状态；非 failed 状态会清空失败原因。
func (s *Store) SetContainerStatus(ctx context.Context, id, status string) error {
	if status == "failed" {
		return s.SetContainerStatusWithReason(ctx, id, status, FailureReasonProvisionFailed)
	}
	return s.SetContainerStatusWithReason(ctx, id, status, "")
}

// SetContainerFailure 原子地把容器置为 failed 并保存结构化原因。
func (s *Store) SetContainerFailure(ctx context.Context, id, reason string) error {
	return s.SetContainerStatusWithReason(ctx, id, "failed", reason)
}

func (s *Store) SetContainerStatusWithReason(ctx context.Context, id, status, reason string) error {
	if err := validateContainerStatus(status); err != nil {
		return err
	}
	if err := validateFailureReason(status, reason); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE containers SET status = ?, failure_reason = ?, updated_at = datetime('now') WHERE id = ?`, status, nullableString(reason), id)
	if err != nil {
		return fmt.Errorf("set container status: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set container status rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set container status %s: %w", id, ErrNotFound)
	}
	return nil
}

// SetContainerCatalogProfile 更新容器的 catalog profile 绑定（激活链第一步：
// 先写 DB 期望态，再 patch 集群侧——顺序见 issue #111）。空串表示解绑，
// profile 不存在由调用方在写库前校验（外键约束兜底冲突映射）。
func (s *Store) SetContainerCatalogProfile(ctx context.Context, id, profileID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE containers SET catalog_profile_id = ?, updated_at = datetime('now') WHERE id = ?`, nullableString(profileID), id)
	if err != nil {
		return mapStorageError("set container catalog profile", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set container catalog profile rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set container catalog profile %s: %w", id, ErrNotFound)
	}
	return nil
}

// RetryFailedContainer 以 CAS 方式将可重试失败恢复为 creating（白名单 =
// RetryableFailureReasons，与 reconciler 判定同源）。
func (s *Store) RetryFailedContainer(ctx context.Context, id string) (bool, error) {
	placeholders := make([]string, len(RetryableFailureReasons))
	args := make([]any, 0, len(RetryableFailureReasons)+1)
	args = append(args, id)
	for i, r := range RetryableFailureReasons {
		placeholders[i] = "?"
		args = append(args, r)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE containers
        SET status = 'creating', failure_reason = NULL, updated_at = datetime('now')
        WHERE id = ? AND status = 'failed' AND failure_reason IN (`+strings.Join(placeholders, ", ")+`)`, args...)
	if err != nil {
		return false, fmt.Errorf("retry failed container: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("retry failed container rows affected: %w", err)
	}
	return n == 1, nil
}

// ConditionalRecover 轻路径条件迁移（#88）：仅 failed(runtime_unavailable) →
// running。影响行数 0 = 状态已被抢先（released/deleting 等），不迁移——
// 防迟到注册覆盖（ADR 0005 决策 5）。
func (s *Store) ConditionalRecover(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE containers
        SET status = 'running', failure_reason = NULL, updated_at = datetime('now')
        WHERE id = ? AND status = 'failed' AND failure_reason = ?`,
		id, FailureReasonRuntimeUnavailable)
	if err != nil {
		return false, fmt.Errorf("conditional recover: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("conditional recover rows affected: %w", err)
	}
	return n == 1, nil
}

// ConditionalRelease 释放条件迁移（#117）：running/failed → released。CAS 语义
// ——必须先于 Scale 0 执行（顺序硬约束）：CAS 前的 60s reconcile 窗口会按
// 旧状态的 replicas 期望（1）把 0 副本修回。影响行数 0 = 状态已变（creating
// 不可释 / 已 released），由调用方决定幂等或冲突。
func (s *Store) ConditionalRelease(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE containers
        SET status = 'released', failure_reason = NULL, updated_at = datetime('now')
        WHERE id = ? AND status IN ('running', 'failed')`,
		id)
	if err != nil {
		return false, fmt.Errorf("conditional release: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("conditional release rows affected: %w", err)
	}
	return n == 1, nil
}

// ConditionalWake 唤醒条件迁移（#117）：仅 released → running。CAS 语义——
// 先于 Scale 1（同 ConditionalRelease 的 drift 防序，方向相反）。影响行数 0 =
// 状态已变（并发唤醒/已 running/被 deleting），调用方按冲突处理。
func (s *Store) ConditionalWake(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE containers
        SET status = 'running', failure_reason = NULL, updated_at = datetime('now')
        WHERE id = ? AND status = 'released'`,
		id)
	if err != nil {
		return false, fmt.Errorf("conditional wake: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("conditional wake rows affected: %w", err)
	}
	return n == 1, nil
}

func setContainerStatus(q queryer, ctx context.Context, id, status string) error {
	reason := ""
	if status == "failed" {
		reason = FailureReasonProvisionFailed
	}
	res, err := q.ExecContext(ctx, `UPDATE containers SET status = ?, failure_reason = ?, updated_at = datetime('now') WHERE id = ?`, status, nullableString(reason), id)
	if err != nil {
		return fmt.Errorf("set container status: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set container status rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set container status %s: %w", id, ErrNotFound)
	}
	return nil
}

// SetK8sRefs 写入 Kubernetes 引用快照，不写入 Secret 内容。
func (s *Store) SetK8sRefs(ctx context.Context, id string, refs K8sRefs) error {
	raw, err := json.Marshal(refs)
	if err != nil {
		return fmt.Errorf("marshal k8s refs: %w", err)
	}
	if err := validateJSONContent(raw); err != nil {
		return fmt.Errorf("validate k8s refs: %w", err)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE containers SET k8s_refs_json = ?, updated_at = datetime('now') WHERE id = ?`, string(raw), id)
	if err != nil {
		return fmt.Errorf("set k8s refs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set k8s refs rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set k8s refs %s: %w", id, ErrNotFound)
	}
	return nil
}

// GetDesiredConfig 获取期望配置和当前 revision。
func (s *Store) GetDesiredConfig(ctx context.Context, id string) (DesiredConfig, int64, error) {
	var raw sql.NullString
	var revision int64
	err := s.db.QueryRowContext(ctx, `SELECT config_json, desired_revision FROM containers WHERE id = ?`, id).Scan(&raw, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, fmt.Errorf("get desired config %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("get desired config %s: %w", id, err)
	}
	if !raw.Valid || raw.String == "" {
		return nil, revision, nil
	}
	cfg, err := ParseDesiredConfig([]byte(raw.String))
	if err != nil {
		return nil, 0, fmt.Errorf("decode stored desired config: %w", err)
	}
	return cfg, revision, nil
}
func (s *Store) SetDesiredConfig(ctx context.Context, id string, cfg DesiredConfig) (int64, error) {
	if _, err := ParseDesiredConfig(cfg); err != nil {
		return 0, err
	}
	var revision int64
	err := s.db.QueryRowContext(ctx, `UPDATE containers
		SET config_json = ?, desired_revision = desired_revision + 1, updated_at = datetime('now')
		WHERE id = ?
		RETURNING desired_revision`, string(cfg), id).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("set desired config %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return 0, fmt.Errorf("set desired config: %w", err)
	}
	return revision, nil
}

// SetDesiredConfigIfRevision 使用 expectedRevision 做原子配置更新。
func (s *Store) SetDesiredConfigIfRevision(ctx context.Context, id string, expectedRevision int64, cfg DesiredConfig) (int64, error) {
	if _, err := ParseDesiredConfig(cfg); err != nil {
		return 0, err
	}
	var revision int64
	err := s.db.QueryRowContext(ctx, `UPDATE containers
		SET config_json = ?, desired_revision = desired_revision + 1, updated_at = datetime('now')
		WHERE id = ? AND desired_revision = ?
		RETURNING desired_revision`, string(cfg), id, expectedRevision).Scan(&revision)
	if err == nil {
		return revision, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("set desired config if revision: %w", err)
	}
	var currentRevision int64
	err = s.db.QueryRowContext(ctx, `SELECT desired_revision FROM containers WHERE id = ?`, id).Scan(&currentRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("set desired config %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return 0, fmt.Errorf("check desired config revision %s: %w", id, err)
	}
	return 0, fmt.Errorf("set desired config %s revision %d (current %d): %w", id, expectedRevision, currentRevision, ErrConflict)
}
func (s *Store) CreateSession(ctx context.Context, sess *Session) error {
	if sess == nil {
		return errors.New("storage: nil session")
	}
	if _, err := s.GetContainer(ctx, sess.ContainerID); err != nil {
		return fmt.Errorf("create session container: %w", err)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions (id, container_id, thread_id, status, model) VALUES (?, ?, ?, ?, ?)`, sess.ID, sess.ContainerID, nullableString(sess.ThreadID), sess.Status, nullableString(sess.Model))
	if err != nil {
		return mapStorageError("create session", err)
	}
	return nil
}

// GetSession 获取会话登记。
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	var sess Session
	err := s.db.QueryRowContext(ctx, `SELECT id, container_id, COALESCE(thread_id,''), status, COALESCE(model,''), created_at, updated_at, COALESCE(closed_at,'') FROM sessions WHERE id = ?`, id).
		Scan(&sess.ID, &sess.ContainerID, &sess.ThreadID, &sess.Status, &sess.Model, &sess.CreatedAt, &sess.UpdatedAt, &sess.ClosedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, fmt.Errorf("get session %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Session{}, fmt.Errorf("get session %s: %w", id, err)
	}
	return sess, nil
}

func (s *Store) SetSessionStatus(ctx context.Context, id, status string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET status = ?, updated_at = datetime('now') WHERE id = ?`, status, id)
	if err != nil {
		return fmt.Errorf("set session status: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set session status rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set session status %s: %w", id, ErrNotFound)
	}
	return nil
}
func (s *Store) SetSessionThread(ctx context.Context, id, threadID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET thread_id = ?, updated_at = datetime('now') WHERE id = ?`, threadID, id)
	if err != nil {
		return fmt.Errorf("set session thread: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set session thread rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set session thread %s: %w", id, ErrNotFound)
	}
	return nil
}
func (s *Store) CloseSession(ctx context.Context, id, status string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE sessions SET status = ?, closed_at = datetime('now'), updated_at = datetime('now') WHERE id = ?`, status, id)
	if err != nil {
		return fmt.Errorf("close session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("close session rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("close session %s: %w", id, ErrNotFound)
	}
	return nil
}
func (s *Store) ListSessions(ctx context.Context) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, container_id, COALESCE(thread_id,''), status, COALESCE(model,''), created_at, updated_at, COALESCE(closed_at,'') FROM sessions ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()
	result := make([]Session, 0)
	for rows.Next() {
		var sess Session
		if err := rows.Scan(&sess.ID, &sess.ContainerID, &sess.ThreadID, &sess.Status, &sess.Model, &sess.CreatedAt, &sess.UpdatedAt, &sess.ClosedAt); err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}
		result = append(result, sess)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sessions rows: %w", err)
	}
	return result, nil
}

func validateCatalogProfile(profile *CatalogProfile) error {
	if profile == nil {
		return errors.New("storage: nil catalog profile")
	}
	if strings.TrimSpace(profile.ID) == "" || strings.TrimSpace(profile.Framework) == "" || strings.TrimSpace(profile.Name) == "" {
		return fmt.Errorf("%w: catalog profile id, framework and name are required", ErrInvalid)
	}
	if profile.DataJSON == "" {
		return fmt.Errorf("%w: catalog profile data is required", ErrInvalid)
	}
	if err := validateJSONContent([]byte(profile.DataJSON)); err != nil {
		return fmt.Errorf("validate catalog profile: %w", err)
	}
	if !IsJSONObject([]byte(profile.DataJSON)) {
		return fmt.Errorf("%w: catalog profile data must be a JSON object", ErrInvalid)
	}
	if profile.UpstreamAlias != "" && !IsValidUpstreamAlias(profile.UpstreamAlias) {
		return fmt.Errorf("%w: upstreamAlias must match ^[a-z0-9]([a-z0-9-]*[a-z0-9])?$ (<=63 chars)", ErrInvalid)
	}
	return nil
}

// IsValidUpstreamAlias 校验预置上游组别名：与 ADR 0010 的 Secret 键形状一致
// （小写字母/数字/中划线，首尾非中划线，<=63）——它将被拼进
// upstream-<alias>-base-url 键名，形状不合规即拒。
func IsValidUpstreamAlias(alias string) bool {
	if alias == "" || len(alias) > 63 {
		return false
	}
	for i, r := range alias {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '-':
			if i == 0 || i == len(alias)-1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// IsJSONObject reports whether raw is a valid JSON object.
func IsJSONObject(raw []byte) bool {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	_, ok := value.(map[string]any)
	return ok
}

// nullableAlias 把空别名写成 NULL（可空列语义：NULL = 未关联）。
func nullableAlias(alias string) any {
	if alias == "" {
		return nil
	}
	return alias
}

// CreateCatalogProfile 创建由客户端指定 ID 的 catalog profile。
func (s *Store) CreateCatalogProfile(ctx context.Context, profile *CatalogProfile) error {
	if err := validateCatalogProfile(profile); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO catalog_profiles (id, framework, name, data_json, upstream_alias) VALUES (?, ?, ?, ?, ?)`,
		profile.ID, profile.Framework, profile.Name, profile.DataJSON, nullableAlias(profile.UpstreamAlias))
	if err != nil {
		return mapStorageError("create catalog profile", err)
	}
	return nil
}

// UpdateCatalogProfile 更新 profile 的可变字段；ID 是路径主键，不随 body 改变。
func (s *Store) UpdateCatalogProfile(ctx context.Context, id string, profile *CatalogProfile) error {
	if err := validateCatalogProfile(profile); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE catalog_profiles SET framework = ?, name = ?, data_json = ?, upstream_alias = ?, updated_at = datetime('now') WHERE id = ?`,
		profile.Framework, profile.Name, profile.DataJSON, nullableAlias(profile.UpstreamAlias), id)
	if err != nil {
		return mapStorageError("update catalog profile", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update catalog profile rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("update catalog profile %s: %w", id, ErrNotFound)
	}
	return nil
}

// DeleteCatalogProfile 删除 profile；外键引用会被映射为 ErrConflict。
func (s *Store) DeleteCatalogProfile(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM catalog_profiles WHERE id = ?`, id)
	if err != nil {
		return mapStorageError("delete catalog profile", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete catalog profile rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("delete catalog profile %s: %w", id, ErrNotFound)
	}
	return nil
}

func (s *Store) GetCatalogProfile(ctx context.Context, id string) (CatalogProfile, error) {
	var p CatalogProfile
	var alias sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT id, framework, name, data_json, updated_at, upstream_alias FROM catalog_profiles WHERE id = ?`, id).Scan(&p.ID, &p.Framework, &p.Name, &p.DataJSON, &p.UpdatedAt, &alias)
	if errors.Is(err, sql.ErrNoRows) {
		return CatalogProfile{}, fmt.Errorf("get catalog profile %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return CatalogProfile{}, fmt.Errorf("get catalog profile %s: %w", id, err)
	}
	p.UpstreamAlias = alias.String
	return p, nil
}
func (s *Store) ListCatalogProfiles(ctx context.Context) ([]CatalogProfile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, framework, name, data_json, updated_at, upstream_alias FROM catalog_profiles ORDER BY framework, name, id`)
	if err != nil {
		return nil, fmt.Errorf("list catalog profiles: %w", err)
	}
	defer rows.Close()
	result := make([]CatalogProfile, 0)
	for rows.Next() {
		var p CatalogProfile
		var alias sql.NullString
		if err := rows.Scan(&p.ID, &p.Framework, &p.Name, &p.DataJSON, &p.UpdatedAt, &alias); err != nil {
			return nil, fmt.Errorf("scan catalog profile: %w", err)
		}
		p.UpstreamAlias = alias.String
		result = append(result, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list catalog profiles rows: %w", err)
	}
	return result, nil
}
func (s *Store) AppendAuditLog(ctx context.Context, entry *AuditLog) error {
	return appendAuditLog(s.db, ctx, entry)
}
func appendAuditLog(q queryer, ctx context.Context, entry *AuditLog) error {
	if entry == nil {
		return errors.New("storage: nil audit log")
	}
	if err := validateJSONContent([]byte(entry.DetailJSON)); err != nil {
		return fmt.Errorf("validate audit detail: %w", err)
	}
	_, err := q.ExecContext(ctx, `INSERT INTO audit_logs (id, who, action, target, detail_json) VALUES (?, ?, ?, ?, ?)`, entry.ID, entry.Who, entry.Action, entry.Target, nullableString(entry.DetailJSON))
	if err != nil {
		return mapStorageError("append audit log", err)
	}
	return nil
}

// Tx 是 storage 事务写入上下文。
type Tx struct{ tx *sql.Tx }

func (s *Store) WithTx(ctx context.Context, fn func(*Tx) error) error {
	if fn == nil {
		return errors.New("storage: nil transaction function")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin storage transaction: %w", err)
	}
	if err := fn(&Tx{tx: tx}); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("storage transaction: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit storage transaction: %w", err)
	}
	return nil
}
func (t *Tx) SetContainerStatus(ctx context.Context, id, status string) error {
	if err := validateContainerStatus(status); err != nil {
		return err
	}
	return setContainerStatus(t.tx, ctx, id, status)
}
func (t *Tx) AppendAuditLog(ctx context.Context, entry *AuditLog) error {
	return appendAuditLog(t.tx, ctx, entry)
}
