package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	apperr "github.com/lorelum/agent-platform/internal/apperr"
	taskenv "github.com/lorelum/agent-platform/internal/execution/environment"
	workerimage "github.com/lorelum/agent-platform/internal/image"
)

// ErrFrameworkImageUnavailable distinguishes an unconfigured provisioning target
// from an ordinary management lookup miss.

func readFrameworkImage(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, framework string) (taskenv.FrameworkImage, error) {
	var image taskenv.FrameworkImage
	err := q.QueryRowContext(ctx, `SELECT framework, repository, tag, updated_at FROM framework_images WHERE framework = ?`, framework).
		Scan(&image.Framework, &image.Repository, &image.Tag, &image.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return image, fmt.Errorf("get framework image %s: %w", framework, apperr.ErrNotFound)
	}
	if err != nil {
		return image, fmt.Errorf("get framework image: %w", err)
	}
	if err := taskenv.ValidateFrameworkImageValues(image); err != nil {
		return taskenv.FrameworkImage{}, err
	}
	return image, nil
}

// requireFrameworkImage runs inside the registration transaction. A concurrent
// DELETE cannot commit a missing mapping together with a new container reference.
func requireFrameworkImage(ctx context.Context, tx *sql.Tx, framework string) error {
	_, err := readFrameworkImage(ctx, tx, framework)
	if errors.Is(err, apperr.ErrNotFound) {
		return fmt.Errorf("framework %s: %w: %w", framework, taskenv.ErrFrameworkImageUnavailable, err)
	}
	return err
}

func (s *Store) GetFrameworkImage(ctx context.Context, framework string) (taskenv.FrameworkImage, error) {
	return readFrameworkImage(ctx, s.db, framework)
}

func (s *Store) ListFrameworkImages(ctx context.Context) ([]taskenv.FrameworkImage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT framework, repository, tag, updated_at FROM framework_images ORDER BY framework`)
	if err != nil {
		return nil, fmt.Errorf("list framework images: %w", err)
	}
	defer rows.Close()
	images := make([]taskenv.FrameworkImage, 0)
	for rows.Next() {
		var image taskenv.FrameworkImage
		if err := rows.Scan(&image.Framework, &image.Repository, &image.Tag, &image.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan framework image: %w", err)
		}
		if err := taskenv.ValidateFrameworkImageValues(image); err != nil {
			return nil, err
		}
		images = append(images, image)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list framework images rows: %w", err)
	}
	return images, nil
}

func (s *Store) CreateFrameworkImage(ctx context.Context, image *taskenv.FrameworkImage) error {
	if err := taskenv.ValidateFrameworkImage(image); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO framework_images(framework, repository, tag) VALUES(?, ?, ?)`, image.Framework, image.Repository, image.Tag)
	if err != nil {
		return mapStorageError("create framework image", err)
	}
	return nil
}

func (s *Store) UpdateFrameworkImage(ctx context.Context, framework string, image *taskenv.FrameworkImage) error {
	if image == nil {
		return fmt.Errorf("nil framework image: %w", apperr.ErrInvalid)
	}
	updated := *image
	if updated.Framework != "" && updated.Framework != framework {
		return fmt.Errorf("framework is immutable: %w", apperr.ErrInvalid)
	}
	updated.Framework = framework
	if err := taskenv.ValidateFrameworkImage(&updated); err != nil {
		return err
	}
	current, err := s.GetFrameworkImage(ctx, framework)
	if err != nil {
		return err
	}
	if current.Repository == updated.Repository && current.Tag == updated.Tag {
		return nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE framework_images SET repository = ?, tag = ?, updated_at = datetime('now') WHERE framework = ?`, updated.Repository, updated.Tag, framework)
	if err != nil {
		return mapStorageError("update framework image", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update framework image rows: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("update framework image: %w", apperr.ErrNotFound)
	}
	return nil
}

func (s *Store) DeleteFrameworkImage(ctx context.Context, framework string) error {
	if err := workerimage.ValidateFramework(framework); err != nil {
		return fmt.Errorf("delete framework image: %w: %w", apperr.ErrInvalid, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete framework image: %w", err)
	}
	defer tx.Rollback()
	if _, err := readFrameworkImage(ctx, tx, framework); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM containers WHERE framework = ? AND framework <> 'codex'`, framework).Scan(&count); err != nil {
		return fmt.Errorf("count framework references: %w", err)
	}
	if count != 0 {
		return fmt.Errorf("framework image is referenced: %w", apperr.ErrConflict)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM framework_images WHERE framework = ?`, framework); err != nil {
		return mapStorageError("delete framework image", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete framework image: %w", err)
	}
	return nil
}

// ConfigureFrameworkImage is the narrow offline initialization/recovery write.
// It never overwrites a different value without explicit consent. The caller must
// stop the service writer before opening its DB (all pending migrations run).
func (s *Store) ConfigureFrameworkImage(ctx context.Context, image *taskenv.FrameworkImage, overwrite bool) error {
	if err := taskenv.ValidateFrameworkImage(image); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin configure framework image: %w", err)
	}
	defer tx.Rollback()
	current, err := readFrameworkImage(ctx, tx, image.Framework)
	switch {
	case errors.Is(err, apperr.ErrNotFound):
		_, err = tx.ExecContext(ctx, `INSERT INTO framework_images(framework,repository,tag) VALUES(?,?,?)`, image.Framework, image.Repository, image.Tag)
	case err != nil:
		// An explicitly authorized overwrite can repair a malformed stored image.
		if !overwrite || !errors.Is(err, workerimage.ErrInvalid) {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE framework_images SET repository=?, tag=?, updated_at=datetime('now') WHERE framework=?`, image.Repository, image.Tag, image.Framework)
	case current.Repository == image.Repository && current.Tag == image.Tag:
		return nil
	case !overwrite:
		return fmt.Errorf("framework image differs; explicit overwrite required: %w", apperr.ErrConflict)
	default:
		_, err = tx.ExecContext(ctx, `UPDATE framework_images SET repository=?, tag=?, updated_at=datetime('now') WHERE framework=?`, image.Repository, image.Tag, image.Framework)
	}
	if err != nil {
		return mapStorageError("configure framework image", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit configure framework image: %w", err)
	}
	return nil
}
