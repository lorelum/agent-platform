package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	agentconfig "github.com/lorelum/agent-platform/internal/controlplane/assembly/agentconfig"
	environment "github.com/lorelum/agent-platform/internal/controlplane/environment"
	apperr "github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	audit "github.com/lorelum/agent-platform/internal/controlplane/support/audit"
	secretpolicy "github.com/lorelum/agent-platform/internal/controlplane/support/secretpolicy"
	"github.com/lorelum/agent-platform/internal/controlplane/usecase"
	"github.com/pressly/goose/v3"
	goosedb "github.com/pressly/goose/v3/database"
	"io/fs"
	modernsqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
	"strings"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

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
	db.SetMaxOpenConns(1)
	migrations, err := migrationProvider(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := migrations.Up(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("goose up: %w", err)
	}
	db.SetMaxOpenConns(0)
	return &Store{db: db}, nil
}

func migrationProvider(db *sql.DB) (*goose.Provider, error) {
	migrations, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("open embedded migrations: %w", err)
	}
	store, err := goosedb.NewStore(goosedb.DialectSQLite3, "goose_db_version")
	if err != nil {
		return nil, fmt.Errorf("configure SQLite migration store: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectCustom, db, migrations,
		goose.WithStore(sqliteMigrationStore{Store: store}), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return nil, fmt.Errorf("configure SQLite migrations: %w", err)
	}
	return provider, nil
}

type sqliteMigrationStore struct{ goosedb.Store }

// Historical databases can have a version table without Goose's version-zero row.
func (s sqliteMigrationStore) TableExists(ctx context.Context, db goosedb.DBTxConn) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM main.sqlite_schema WHERE type = 'table' AND name = ? COLLATE NOCASE
	)`, s.Tablename()).Scan(&exists)
	return exists, err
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

func (s *Store) NextPaseoEpoch(ctx context.Context) (uint64, error) {
	var epoch uint64
	if err := s.db.QueryRowContext(ctx, `UPDATE paseo_epochs SET epoch=epoch+1 RETURNING epoch`).Scan(&epoch); err != nil {
		return 0, fmt.Errorf("allocate Paseo lifecycle epoch: %w", err)
	}
	return epoch, nil
}

// A disabled Host still needs its conversation provider to open existing history.
func (s *Store) PaseoConversationHost(ctx context.Context, owner, worker string) (bool, error) {
	var offer bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM containers w WHERE w.id=? AND w.owner_user_id=? AND (w.custom_enabled=1 OR EXISTS (
			SELECT 1 FROM agent_conversations c WHERE c.worker_id=w.id AND c.owner_user_id=w.owner_user_id)))`, worker, owner).Scan(&offer)
	if err != nil {
		return false, fmt.Errorf("read Worker conversation availability: %w", err)
	}
	return offer, nil
}

func (s *Store) AbsentPaseoWorkers(ctx context.Context, ids []string) ([]string, error) {
	input, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("encode Paseo Worker IDs: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT input.value FROM json_each(?) AS input
		WHERE NOT EXISTS (SELECT 1 FROM containers WHERE id=input.value)
		ORDER BY input.key`, string(input))
	if err != nil {
		return nil, fmt.Errorf("query absent Paseo Workers: %w", err)
	}
	defer rows.Close()
	absent := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan absent Paseo Worker: %w", err)
		}
		absent = append(absent, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read absent Paseo Workers: %w", err)
	}
	return absent, nil
}

type rowScanner interface{ Scan(...any) error }
type queryer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func scanContainer(row rowScanner) (environment.Container, error) {
	var c environment.Container
	var resources, profile, config, refs, idem, hash, failureReason, snapshot sql.NullString
	if err := row.Scan(&c.ID, &c.Name, &c.Framework, &c.Status, &failureReason, &resources, &profile, &config, &c.DesiredRevision, &refs, &idem, &hash, &c.CreatedAt, &c.UpdatedAt, &snapshot, &c.DisabledRelease, &c.OwnerUserID, &c.PaseoRevision, &c.CustomEnabled); err != nil {
		return environment.Container{}, err
	}
	c.CatalogSnapshotJSON = snapshot.String
	c.FailureReason = failureReason.String
	c.ResourcesJSON, c.CatalogProfileID, c.ConfigJSON, c.K8sRefsJSON = resources.String, profile.String, config.String, refs.String
	c.IdempotencyKey, c.CreateRequestHash = idem.String, hash.String
	return c, nil
}

const containerSelect = `SELECT id, name, framework, status, failure_reason, resources_json, catalog_profile_id,
    config_json, desired_revision, k8s_refs_json, idempotency_key, create_request_hash, created_at, updated_at, catalog_snapshot_json, disabled_release, COALESCE(owner_user_id,''), paseo_revision, custom_enabled FROM containers`

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func mapStorageError(op string, err error) error {
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "unique constraint") || strings.Contains(lower, "constraint failed") {
		return fmt.Errorf("%s: %w", op, apperr.ErrConflict)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// CreateContainerIdempotent 原子登记容器并持久化 Idempotency-Key 关系。
// 返回 existing=true 表示这是同一请求的幂等重放。maxActive <= 0 表示不限制。
func (s *Store) CreateContainerIdempotent(ctx context.Context, input *usecase.CreateEnvironmentInput, idempotencyKey, requestHash string, maxActive int) (existing environment.Container, replay bool, err error) {
	if input == nil {
		return environment.Container{}, false, errors.New("storage: nil container")
	}
	c := &input.Container
	c.OwnerUserID = accounts.OwnerID(ctx)
	if err := environment.PrepareContainer(c, true); err != nil {
		return environment.Container{}, false, err
	}
	if err := agentconfig.ValidateAppliedOMP(input.OMPConfig); err != nil {
		return environment.Container{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return environment.Container{}, false, fmt.Errorf("begin create container: %w", err)
	}
	defer tx.Rollback()
	if idempotencyKey != "" {
		row := tx.QueryRowContext(ctx, containerSelect+` WHERE idempotency_key = ? AND COALESCE(owner_user_id,'')=?`, idempotencyKey, accounts.OwnerID(ctx))
		if stored, scanErr := scanContainer(row); scanErr == nil {
			if stored.CreateRequestHash != requestHash {
				return environment.Container{}, false, fmt.Errorf("idempotency key reused with different request: %w", apperr.ErrConflict)
			}
			return stored, true, nil
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return environment.Container{}, false, fmt.Errorf("lookup idempotency key: %w", scanErr)
		}
	}
	if c.CatalogProfileID != "" {
		var alias, data, framework string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(upstream_alias, ''), data_json, framework FROM catalog_profiles WHERE id = ?`, c.CatalogProfileID).Scan(&alias, &data, &framework)
		if errors.Is(err, sql.ErrNoRows) {
			return environment.Container{}, false, fmt.Errorf("catalog profile disappeared before acceptance: %w", apperr.ErrConflict)
		}
		if err != nil {
			return environment.Container{}, false, fmt.Errorf("read catalog upstream for acceptance: %w", err)
		}
		if err := agentconfig.ValidateCatalogBinding(c.Framework, agentconfig.CatalogProfile{ID: c.CatalogProfileID, Framework: framework, DataJSON: data}); err != nil {
			return environment.Container{}, false, err
		}
		prepared, prepareErr := agentconfig.AcceptCatalogData(data)
		if prepareErr != nil {
			return environment.Container{}, false, prepareErr
		}
		c.CatalogSnapshotJSON = prepared
		if alias == "" || alias != input.CatalogUpstreamAlias {
			return environment.Container{}, false, fmt.Errorf("catalog upstream changed before acceptance: %w", apperr.ErrConflict)
		}
	}
	if err := pinResidentCandidate(ctx, tx, input); err != nil {
		return environment.Container{}, false, err
	}
	if maxActive > 0 {
		var count int
		// 配额只数占真实容量的状态：deleting（瞬态——purge 执行中/失败残留，
		// ADR 0013 起行随 purge 删除，集群对象已删零占用）与 released（已缩
		// 容）不占位——计入会让历史 purge 侵蚀配额（#134 live 事故：2 活 +
		// 8 墓碑触顶 409）。
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM containers WHERE status NOT IN ('`+environment.StatusReleased+`', '`+environment.StatusDeleting+`')`).Scan(&count); err != nil {
			return environment.Container{}, false, fmt.Errorf("count active containers: %w", err)
		}
		if count >= maxActive {
			return environment.Container{}, false, fmt.Errorf("active container limit %d reached: %w", maxActive, apperr.ErrLimit)
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO containers
        (id, name, framework, status, failure_reason, resources_json, catalog_profile_id, config_json, desired_revision, k8s_refs_json, idempotency_key, create_request_hash, catalog_snapshot_json, owner_user_id, custom_enabled)
        VALUES (?, ?, ?, '`+environment.StatusCreating+`', NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, c.ID, c.Name, c.Framework, nullableString(c.ResourcesJSON), nullableString(c.CatalogProfileID), nullableString(c.ConfigJSON), c.DesiredRevision, nullableString(c.K8sRefsJSON), nullableString(idempotencyKey), nullableString(requestHash), nullableString(c.CatalogSnapshotJSON), nullableString(accounts.OwnerID(ctx)), c.CustomEnabled)
	if err != nil {
		_ = tx.Rollback()
		// 并发请求可能在本次事务检查之后先写入同一 key；
		// 重新读取并按 hash 判断，避免把正常重放误报为普通冲突。
		if idempotencyKey != "" {
			if stored, lookupErr := s.GetContainerByIdempotencyKey(ctx, idempotencyKey); lookupErr == nil {
				if stored.CreateRequestHash == requestHash {
					return stored, true, nil
				}
				return environment.Container{}, false, fmt.Errorf("idempotency key reused with different request: %w", apperr.ErrConflict)
			}
		}
		return environment.Container{}, false, mapStorageError("create container", err)
	}
	if err := requireReference(ctx, tx, c.ID, "catalog_profiles", c.CatalogProfileID); err != nil {
		return environment.Container{}, false, err
	}
	if err := pinAppliedOMP(ctx, tx, c.ID, input.OMPConfig); err != nil {
		return environment.Container{}, false, err
	}
	if err := pinInitialSkills(ctx, tx, c.ID, input.InitialSkills); err != nil {
		return environment.Container{}, false, err
	}
	if err := pinGitHubConfig(ctx, tx, c.ID, input.GitHubConfigID); err != nil {
		return environment.Container{}, false, err
	}
	if err := pinLarkConfig(ctx, tx, c.ID, input.LarkConfigID); err != nil {
		return environment.Container{}, false, err
	}
	if err := pinInitialInstructions(ctx, tx, c.ID, input.InitialInstructions); err != nil {
		return environment.Container{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return environment.Container{}, false, fmt.Errorf("commit create container: %w", err)
	}
	return *c, false, nil
}

// GetContainerByIdempotencyKey 按持久化幂等键查找容器。
func (s *Store) GetContainerByIdempotencyKey(ctx context.Context, key string) (environment.Container, error) {
	if key == "" {
		return environment.Container{}, fmt.Errorf("idempotency key is empty: %w", apperr.ErrInvalid)
	}
	c, err := scanContainer(s.db.QueryRowContext(ctx, containerSelect+` WHERE idempotency_key = ? AND COALESCE(owner_user_id,'')=?`, key, accounts.OwnerID(ctx)))
	if errors.Is(err, sql.ErrNoRows) {
		return environment.Container{}, fmt.Errorf("get idempotent container: %w", apperr.ErrNotFound)
	}
	if err != nil {
		return environment.Container{}, fmt.Errorf("get idempotent container: %w", err)
	}
	return c, nil
}

// GetContainer 获取容器。
func (s *Store) GetContainer(ctx context.Context, id string) (environment.Container, error) {
	if err := checkOwner(ctx, s.db, "containers", id); err != nil {
		return environment.Container{}, err
	}
	c, err := scanContainer(s.db.QueryRowContext(ctx, containerSelect+` WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return environment.Container{}, fmt.Errorf("get container %s: %w", id, apperr.ErrNotFound)
	}
	if err != nil {
		return environment.Container{}, fmt.Errorf("get container %s: %w", id, err)
	}
	return c, nil
}

// ListContainers 列出容器。
func (s *Store) ListContainers(ctx context.Context) ([]environment.Container, error) {
	rows, err := s.db.QueryContext(ctx, containerSelect+` WHERE (?='' OR owner_user_id=?) ORDER BY created_at, id`, accounts.OwnerID(ctx), accounts.OwnerID(ctx))
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	defer rows.Close()
	result := make([]environment.Container, 0)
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
		return containerCursor{}, fmt.Errorf("%w: invalid container page token", apperr.ErrInvalid)
	}
	var cursor containerCursor
	if err := json.Unmarshal(raw, &cursor); err != nil || cursor.CreatedAt == "" || cursor.ID == "" {
		return containerCursor{}, fmt.Errorf("%w: invalid container page token", apperr.ErrInvalid)
	}
	return cursor, nil
}

// ListContainersPageFiltered 在同一页查询中应用 q/status/agent 过滤，避免
// 先分页再过滤导致的漏项与额外查询。游标语义保持 created_at,id 不变，
// 旧 page_token 继续可用。
func (s *Store) ListContainersPageFiltered(ctx context.Context, filter environment.ContainerListFilter, pageToken string, pageSize int) (environment.ContainerPage, error) {
	if pageSize == 0 {
		pageSize = environment.DefaultContainerPageSize
	}
	if pageSize < 1 || pageSize > environment.MaxContainerPageSize {
		return environment.ContainerPage{}, fmt.Errorf("%w: page size must be between 1 and %d", apperr.ErrInvalid, environment.MaxContainerPageSize)
	}
	cursor, err := decodeContainerCursor(pageToken)
	if err != nil {
		return environment.ContainerPage{}, err
	}
	conditions := make([]string, 0, 4)
	args := make([]any, 0, 8)
	if owner := accounts.OwnerID(ctx); owner != "" {
		conditions = append(conditions, "owner_user_id=?")
		args = append(args, owner)
	}
	if filter.Query != "" {
		conditions = append(conditions, `(instr(lower(name), lower(?)) > 0 OR instr(lower(id), lower(?)) > 0)`)
		args = append(args, filter.Query, filter.Query)
	}
	if filter.Status != "" {
		conditions = append(conditions, `status = ?`)
		args = append(args, filter.Status)
	}
	if filter.Agent != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM json_each(
				CASE WHEN json_valid(k8s_refs_json) THEN k8s_refs_json ELSE '{}' END,
				'$.combination.agents'
			) AS installed_agent
			WHERE installed_agent.key = ?
		)`)
		args = append(args, filter.Agent)
	}
	if cursor.CreatedAt != "" {
		conditions = append(conditions, `(created_at > ? OR (created_at = ? AND id > ?))`)
		args = append(args, cursor.CreatedAt, cursor.CreatedAt, cursor.ID)
	}
	query := containerSelect
	if len(conditions) > 0 {
		query += ` WHERE ` + strings.Join(conditions, ` AND `)
	}
	query += ` ORDER BY created_at, id LIMIT ?`
	args = append(args, pageSize+1)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return environment.ContainerPage{}, fmt.Errorf("list containers page: %w", err)
	}
	defer rows.Close()
	items := make([]environment.Container, 0, pageSize)
	for rows.Next() {
		c, err := scanContainer(rows)
		if err != nil {
			return environment.ContainerPage{}, fmt.Errorf("scan container page: %w", err)
		}
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		return environment.ContainerPage{}, fmt.Errorf("list containers page rows: %w", err)
	}
	page := environment.ContainerPage{Items: items}
	if len(items) > pageSize {
		last := items[pageSize-1]
		page.Items = items[:pageSize]
		page.NextPageToken, err = encodeContainerCursor(containerCursor{CreatedAt: last.CreatedAt, ID: last.ID})
		if err != nil {
			return environment.ContainerPage{}, err
		}
	}
	return page, nil
}

// DeleteContainer removes CP resource metadata; append-only audit history survives.
func (s *Store) DeleteContainer(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM containers WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete container %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete container %s rows affected: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("delete container %s: %w", id, apperr.ErrNotFound)
	}
	return nil
}

// SetContainerStatus 更新容器状态；非 failed 状态会清空失败原因。
func (s *Store) SetContainerStatus(ctx context.Context, id, status string) error {
	if status == "failed" {
		return s.SetContainerStatusWithReason(ctx, id, status, environment.FailureReasonProvisionFailed)
	}
	return s.SetContainerStatusWithReason(ctx, id, status, "")
}

// SetContainerFailure 原子地把容器置为 failed 并保存结构化原因。
func (s *Store) SetContainerFailure(ctx context.Context, id, reason string) error {
	return s.SetContainerStatusWithReason(ctx, id, "failed", reason)
}

func (s *Store) SetContainerStatusWithReason(ctx context.Context, id, status, reason string) error {
	if err := environment.ValidateContainerStatus(status); err != nil {
		return err
	}
	if err := environment.ValidateFailureReason(status, reason); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE containers SET status = ?, disabled_release=CASE WHEN ? IN ('running','released') THEN 0 ELSE disabled_release END, failure_reason = ?, updated_at = datetime('now') WHERE id = ?`, status, status, nullableString(reason), id)
	if err != nil {
		return fmt.Errorf("set container status: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set container status rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set container status %s: %w", id, apperr.ErrNotFound)
	}
	return nil
}

// SetContainerCatalogProfile 更新容器的 catalog profile 绑定（激活链第一步：
// 先写 DB 期望态，再 patch 集群侧——顺序见 issue #111）。空串表示解绑，
// profile 不存在由调用方在写库前校验（外键约束兜底冲突映射）。
func (s *Store) SetContainerCatalogProfile(ctx context.Context, id, profileID, snapshot string) error {
	if err := requireReference(ctx, s.db, id, "catalog_profiles", profileID); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE containers SET catalog_profile_id = ?, catalog_snapshot_json = ?, updated_at = datetime('now') WHERE id = ? AND status = 'running'`, nullableString(profileID), snapshot, id)
	if err != nil {
		return mapStorageError("set container catalog profile", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set container catalog profile rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("set container catalog profile %s: %w", id, apperr.ErrNotFound)
	}
	return nil
}

// RetryFailedContainer 以 CAS 方式将可重试失败恢复为 creating（白名单 =
// RetryableFailureReasons，与 reconciler 判定同源）。
func (s *Store) RetryFailedContainer(ctx context.Context, id string) (bool, error) {
	placeholders := make([]string, len(environment.RetryableFailureReasons))
	args := make([]any, 0, len(environment.RetryableFailureReasons)+1)
	args = append(args, id)
	for i, r := range environment.RetryableFailureReasons {
		placeholders[i] = "?"
		args = append(args, r)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE containers
        SET status = '`+environment.StatusCreating+`', failure_reason = NULL, updated_at = datetime('now')
        WHERE id = ? AND status = '`+environment.StatusFailed+`' AND failure_reason IN (`+strings.Join(placeholders, ", ")+`)`, args...)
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
        SET status = '`+environment.StatusRunning+`', disabled_release=0, failure_reason = NULL, updated_at = datetime('now')
        WHERE id = ? AND status = '`+environment.StatusFailed+`' AND failure_reason = ?`,
		id, environment.FailureReasonRuntimeUnavailable)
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
func (s *Store) ConditionalDisableRelease(ctx context.Context, id string, podUID ...string) (bool, error) {
	return s.releaseWorker(ctx, id, true, podUID)
}

func (s *Store) ConditionalRelease(ctx context.Context, id string, podUID ...string) (bool, error) {
	return s.releaseWorker(ctx, id, false, podUID)
}

// ConditionalWake 唤醒条件迁移（#117）：仅 released → creating。CAS 语义——
// 先于 Scale 1（同 ConditionalRelease 的 drift 防序，方向相反）。影响行数 0 =
// 状态已变（并发唤醒/已 running/被 deleting），调用方按冲突处理。
func (s *Store) ConditionalWake(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE containers
        SET status = '`+environment.StatusCreating+`', failure_reason = NULL, updated_at = datetime('now')
        WHERE id = ? AND status = '`+environment.StatusReleased+`'
        AND NOT EXISTS(SELECT 1 FROM agent_run_releases WHERE worker_id=containers.id)`,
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

// SetK8sRefs 写入 Kubernetes 引用快照，不写入 Secret 内容。
func (s *Store) SetK8sRefs(ctx context.Context, id string, refs environment.K8sRefs) error {
	if err := environment.ValidateStorageLayoutVersion(refs.StorageLayoutVersion); err != nil {
		return fmt.Errorf("validate storage layout version: %w", err)
	}
	if refs.StorageLayoutVersion == environment.StorageLayoutV2 {
		if _, hasLegacy := refs.VolumeClaims["paseo-home"]; hasLegacy {
			return fmt.Errorf("storage layout v2 refs must not include paseo-home PVC: %w: %w", environment.ErrSpecDrift, apperr.ErrConflict)
		}
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return fmt.Errorf("marshal k8s refs: %w", err)
	}
	if err := secretpolicy.ValidateJSONContent(raw); err != nil {
		return fmt.Errorf("validate k8s refs: %w", err)
	}
	// One SQL write preserves the admitted target without a read-to-write
	// transaction upgrade (concurrent independent containers must not SQLITE_BUSY).
	// Existing rows reject writes whose storage layout or legacy paseo-home claim
	// conflicts with the stored snapshot.
	res, err := s.db.ExecContext(ctx, `UPDATE containers SET k8s_refs_json = json_patch(?, json_object(
	    'combination', json(COALESCE(json_extract(k8s_refs_json,'$.combination'), json_extract(?,'$.combination'), 'null')),
	    'larkDeliveryVersion', COALESCE(json_extract(k8s_refs_json,'$.larkDeliveryVersion'), json_extract(?,'$.larkDeliveryVersion')),
	    'legacyFacts', json(COALESCE(json_extract(?,'$.legacyFacts'), json_extract(k8s_refs_json,'$.legacyFacts'), 'null'))
	)), updated_at = datetime('now')
	WHERE id = ?
	  AND (
	    k8s_refs_json IS NULL OR k8s_refs_json = ''
	    OR (
	      COALESCE(json_extract(k8s_refs_json,'$.storageLayoutVersion'), '') = ?
	      AND (
	        json_extract(k8s_refs_json,'$.volumeClaims."paseo-home"') IS NULL
	        OR json_extract(k8s_refs_json,'$.volumeClaims."paseo-home"') = ?
	      )
	    )
	  )`, string(raw), string(raw), string(raw), string(raw), id,
		refs.StorageLayoutVersion, refs.VolumeClaims["paseo-home"])
	if err != nil {
		return fmt.Errorf("set k8s refs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set k8s refs rows affected: %w", err)
	}
	if n == 0 {
		var exists int
		if checkErr := s.db.QueryRowContext(ctx, `SELECT 1 FROM containers WHERE id = ?`, id).Scan(&exists); checkErr == nil {
			return fmt.Errorf("set k8s refs %s: storage layout or volume claims conflict with stored layout: %w: %w", id, environment.ErrSpecDrift, apperr.ErrConflict)
		} else if !errors.Is(checkErr, sql.ErrNoRows) {
			return fmt.Errorf("check container %s after refs update: %w", id, checkErr)
		}
		return fmt.Errorf("set k8s refs %s: %w", id, apperr.ErrNotFound)
	}
	return nil
}

// GetDesiredConfig 获取期望配置和当前 revision。
func (s *Store) GetDesiredConfig(ctx context.Context, id string) (environment.DesiredConfig, int64, error) {
	var raw sql.NullString
	var revision int64
	err := s.db.QueryRowContext(ctx, `SELECT config_json, desired_revision FROM containers WHERE id = ?`, id).Scan(&raw, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, fmt.Errorf("get desired config %s: %w", id, apperr.ErrNotFound)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("get desired config %s: %w", id, err)
	}
	if !raw.Valid || raw.String == "" {
		return nil, revision, nil
	}
	cfg, err := environment.ParseDesiredConfig([]byte(raw.String))
	if err != nil {
		return nil, 0, fmt.Errorf("decode stored desired config: %w", err)
	}
	return cfg, revision, nil
}

// SetDesiredConfigIfRevision 使用 expectedRevision 做原子配置更新。
func (s *Store) SetDesiredConfigIfRevision(ctx context.Context, id string, expectedRevision int64, cfg environment.DesiredConfig) (int64, error) {
	if _, err := environment.ParseDesiredConfig(cfg); err != nil {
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
		return 0, fmt.Errorf("set desired config %s: %w", id, apperr.ErrNotFound)
	}
	if err != nil {
		return 0, fmt.Errorf("check desired config revision %s: %w", id, err)
	}
	return 0, fmt.Errorf("set desired config %s revision %d (current %d): %w", id, expectedRevision, currentRevision, apperr.ErrRevisionConflict)
}

// nullableAlias 把空别名写成 NULL（可空列语义：NULL = 未关联）。
func nullableAlias(alias string) any {
	if alias == "" {
		return nil
	}
	return alias
}

func mapCatalogWriteError(op string, err error) error {
	var sqliteErr *modernsqlite.Error
	// catalog_owner_name is this table's only non-primary-key UNIQUE constraint.
	if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return fmt.Errorf("%s: %w", op, apperr.ErrNameConflict)
	}
	return mapStorageError(op, err)
}

// CreateCatalogProfile 创建由客户端指定 ID 的 catalog profile。
func (s *Store) CreateCatalogProfile(ctx context.Context, profile *agentconfig.CatalogProfile) error {
	if err := agentconfig.ValidateCatalogProfile(profile); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO catalog_profiles (id, framework, name, data_json, upstream_alias, owner_user_id) VALUES (?, ?, ?, ?, ?, ?)`,
		profile.ID, profile.Framework, profile.Name, profile.DataJSON, nullableAlias(profile.UpstreamAlias), nullableString(accounts.OwnerID(ctx)))
	if err != nil {
		return mapCatalogWriteError("create catalog profile", err)
	}
	return nil
}

// UpdateCatalogProfile 更新 profile 的可变字段；ID 是路径主键，不随 body 改变。
func (s *Store) UpdateCatalogProfile(ctx context.Context, id string, profile *agentconfig.CatalogProfile) error {
	if err := checkOwner(ctx, s.db, "catalog_profiles", id); err != nil {
		return err
	}
	if err := agentconfig.ValidateCatalogProfile(profile); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE catalog_profiles SET framework = ?, name = ?, data_json = ?, upstream_alias = ?, updated_at = datetime('now') WHERE id = ?`,
		profile.Framework, profile.Name, profile.DataJSON, nullableAlias(profile.UpstreamAlias), id)
	if err != nil {
		return mapCatalogWriteError("update catalog profile", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update catalog profile rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("update catalog profile %s: %w", id, apperr.ErrNotFound)
	}
	return nil
}

// DeleteCatalogProfile 删除 profile；外键引用会被映射为 ErrConflict。
func (s *Store) DeleteCatalogProfile(ctx context.Context, id string) error {
	if err := checkOwner(ctx, s.db, "catalog_profiles", id); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM catalog_profiles WHERE id = ?`, id)
	if err != nil {
		return mapStorageError("delete catalog profile", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete catalog profile rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("delete catalog profile %s: %w", id, apperr.ErrNotFound)
	}
	return nil
}

func (s *Store) GetCatalogProfile(ctx context.Context, id string) (agentconfig.CatalogProfile, error) {
	if err := checkOwner(ctx, s.db, "catalog_profiles", id); err != nil {
		return agentconfig.CatalogProfile{}, err
	}
	var p agentconfig.CatalogProfile
	var alias sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT id, framework, name, data_json, updated_at, upstream_alias FROM catalog_profiles WHERE id = ?`, id).Scan(&p.ID, &p.Framework, &p.Name, &p.DataJSON, &p.UpdatedAt, &alias)
	if errors.Is(err, sql.ErrNoRows) {
		return agentconfig.CatalogProfile{}, fmt.Errorf("get catalog profile %s: %w", id, apperr.ErrNotFound)
	}
	if err != nil {
		return agentconfig.CatalogProfile{}, fmt.Errorf("get catalog profile %s: %w", id, err)
	}
	p.UpstreamAlias = alias.String
	return p, nil
}
func (s *Store) ListCatalogProfiles(ctx context.Context) ([]agentconfig.CatalogProfile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, framework, name, data_json, updated_at, upstream_alias FROM catalog_profiles WHERE (?='' OR owner_user_id=?) ORDER BY framework, name, id`, accounts.OwnerID(ctx), accounts.OwnerID(ctx))
	if err != nil {
		return nil, fmt.Errorf("list catalog profiles: %w", err)
	}
	defer rows.Close()
	result := make([]agentconfig.CatalogProfile, 0)
	for rows.Next() {
		var p agentconfig.CatalogProfile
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
func (s *Store) AppendAuditLog(ctx context.Context, entry *audit.AuditLog) error {
	return appendAuditLog(s.db, ctx, entry)
}

// CatalogActivationRecord catalog 激活链的最新观测（生效回读端点用，#174）：
// 从 append-only 审计流推导；activated 的 result 包含逐阶段观测，
// 可能部分失败或未知，不等同全部成功。failed 携带 profile/err/unknown。

// activationByOperation 只返回 detail_json 中精确携带该 operationId 的审计，
// 避免把同一容器另一个操作窗口的终态误报给调用方。actions 仅由包内常量传入。
func (s *Store) activationByOperation(ctx context.Context, containerID, operationID string, actions ...string) (agentconfig.CatalogActivationRecord, bool, error) {
	if operationID == "" {
		return agentconfig.CatalogActivationRecord{}, false, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(actions)), ",")
	query := `SELECT action, COALESCE(detail_json,''), created_at FROM audit_logs
		WHERE target = ? AND action IN (` + placeholders + `)
		  AND json_valid(detail_json)
		  AND json_extract(detail_json, '$.operationId') = ?
		ORDER BY created_at DESC, rowid DESC LIMIT 1`
	args := make([]any, 0, len(actions)+2)
	args = append(args, "container:"+containerID)
	for _, action := range actions {
		args = append(args, action)
	}
	args = append(args, operationID)
	var rec agentconfig.CatalogActivationRecord
	err := s.db.QueryRowContext(ctx, query, args...).
		Scan(&rec.Action, &rec.DetailJSON, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return agentconfig.CatalogActivationRecord{}, false, nil
	}
	if err != nil {
		return agentconfig.CatalogActivationRecord{}, false, fmt.Errorf("activation by operation: %w", err)
	}
	return rec, true, nil
}

// LatestCatalogActivationByOperation 取指定 operationId 的 catalog 激活链审计。
func (s *Store) LatestCatalogActivationByOperation(ctx context.Context, containerID, operationID string) (agentconfig.CatalogActivationRecord, bool, error) {
	return s.activationByOperation(ctx, containerID, operationID,
		agentconfig.CatalogAcceptedAction, agentconfig.CatalogActivatedAction, agentconfig.CatalogFailedAction)
}

// LatestCatalogActivation 取容器最近一条激活链审计（accepted/activated/failed
// 三类）。排序双键：created_at 为 SQLite datetime('now')（UTC 秒级分辨率），
// 同秒多行以 rowid（插入序，单调）定先后。
func (s *Store) LatestCatalogActivation(ctx context.Context, containerID string) (agentconfig.CatalogActivationRecord, bool, error) {
	var rec agentconfig.CatalogActivationRecord
	err := s.db.QueryRowContext(ctx, `SELECT action, COALESCE(detail_json,''), created_at FROM audit_logs
		WHERE target = ? AND action IN ('`+agentconfig.CatalogAcceptedAction+`','`+agentconfig.CatalogActivatedAction+`','`+agentconfig.CatalogFailedAction+`')
		ORDER BY created_at DESC, rowid DESC LIMIT 1`, "container:"+containerID).
		Scan(&rec.Action, &rec.DetailJSON, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return agentconfig.CatalogActivationRecord{}, false, nil
	}
	if err != nil {
		return agentconfig.CatalogActivationRecord{}, false, fmt.Errorf("latest catalog activation: %w", err)
	}
	return rec, true, nil
}

func appendAuditLog(q queryer, ctx context.Context, entry *audit.AuditLog) error {
	if entry == nil {
		return errors.New("storage: nil audit log")
	}
	if err := secretpolicy.ValidateJSONContent([]byte(entry.DetailJSON)); err != nil {
		return fmt.Errorf("validate audit detail: %w", err)
	}
	_, err := q.ExecContext(ctx, `INSERT INTO audit_logs (id, who, action, target, detail_json) VALUES (?, ?, ?, ?, ?)`, entry.ID, entry.Who, entry.Action, entry.Target, nullableString(entry.DetailJSON))
	if err != nil {
		return mapStorageError("append audit log", err)
	}
	return nil
}

// RegisterEnvironment adopts resident facts without accepting assembly changes.
func (s *Store) RegisterEnvironment(ctx context.Context, container *environment.Container) error {
	if container == nil {
		return errors.New("storage: nil container")
	}
	c := *container
	if err := environment.PrepareContainer(&c, false); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin create container: %w", err)
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO containers
        (id, name, framework, status, failure_reason, resources_json, catalog_profile_id, config_json, desired_revision, k8s_refs_json, catalog_snapshot_json, owner_user_id, custom_enabled)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, c.ID, c.Name, c.Framework, c.Status, nullableString(c.FailureReason), nullableString(c.ResourcesJSON), nullableString(c.CatalogProfileID), nullableString(c.ConfigJSON), c.DesiredRevision, nullableString(c.K8sRefsJSON), nullableString(c.CatalogSnapshotJSON), nullableString(c.OwnerUserID), c.CustomEnabled)
	if err != nil {
		return mapStorageError("create container", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit create container: %w", err)
	}
	*container = c
	return nil
}
