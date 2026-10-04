package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lorelum/agent-platform/internal/workerimage"
)

// ErrFrameworkImageUnavailable distinguishes an unconfigured provisioning target
// from an ordinary management lookup miss.
var ErrFrameworkImageUnavailable = errors.New("storage: framework image unavailable")

const DefaultWorkerFramework = "codex"

// FrameworkImage is the shared desired image for every worker of a framework.
type FrameworkImage struct {
	Framework  string `json:"framework"`
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	UpdatedAt  string `json:"updatedAt"`
}

func validateFrameworkImage(image *FrameworkImage) error {
	if image == nil {
		return fmt.Errorf("nil framework image: %w", ErrInvalid)
	}
	if err := validateFrameworkImageValues(*image); err != nil {
		return fmt.Errorf("framework image: %w: %w", ErrInvalid, err)
	}
	return nil
}

// Read-time corruption is a dependency failure, not an invalid client argument.
// Keep the workerimage sentinel without the storage write-admission ErrInvalid.
func validateFrameworkImageValues(image FrameworkImage) error {
	if err := workerimage.ValidateFramework(image.Framework); err != nil {
		return err
	}
	return workerimage.Validate(image.Repository, image.Tag)
}

func readFrameworkImage(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, framework string) (FrameworkImage, error) {
	var image FrameworkImage
	err := q.QueryRowContext(ctx, `SELECT framework, repository, tag, updated_at FROM framework_images WHERE framework = ?`, framework).
		Scan(&image.Framework, &image.Repository, &image.Tag, &image.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return image, fmt.Errorf("get framework image %s: %w", framework, ErrNotFound)
	}
	if err != nil {
		return image, fmt.Errorf("get framework image: %w", err)
	}
	if err := validateFrameworkImageValues(image); err != nil {
		return FrameworkImage{}, err
	}
	return image, nil
}

// requireFrameworkImage runs inside the registration transaction. A concurrent
// DELETE cannot commit a missing mapping together with a new container reference.
func requireFrameworkImage(ctx context.Context, tx *sql.Tx, framework string) error {
	_, err := readFrameworkImage(ctx, tx, framework)
	if errors.Is(err, ErrNotFound) {
		return fmt.Errorf("framework %s: %w: %w", framework, ErrFrameworkImageUnavailable, err)
	}
	return err
}

func (s *Store) GetFrameworkImage(ctx context.Context, framework string) (FrameworkImage, error) {
	return readFrameworkImage(ctx, s.db, framework)
}

func (s *Store) ListFrameworkImages(ctx context.Context) ([]FrameworkImage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT framework, repository, tag, updated_at FROM framework_images ORDER BY framework`)
	if err != nil {
		return nil, fmt.Errorf("list framework images: %w", err)
	}
	defer rows.Close()
	images := make([]FrameworkImage, 0)
	for rows.Next() {
		var image FrameworkImage
		if err := rows.Scan(&image.Framework, &image.Repository, &image.Tag, &image.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan framework image: %w", err)
		}
		if err := validateFrameworkImageValues(image); err != nil {
			return nil, err
		}
		images = append(images, image)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list framework images rows: %w", err)
	}
	return images, nil
}

func (s *Store) CreateFrameworkImage(ctx context.Context, image *FrameworkImage) error {
	if err := validateFrameworkImage(image); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO framework_images(framework, repository, tag) VALUES(?, ?, ?)`, image.Framework, image.Repository, image.Tag)
	if err != nil {
		return mapStorageError("create framework image", err)
	}
	return nil
}

func (s *Store) UpdateFrameworkImage(ctx context.Context, framework string, image *FrameworkImage) error {
	if image == nil {
		return fmt.Errorf("nil framework image: %w", ErrInvalid)
	}
	updated := *image
	if updated.Framework != "" && updated.Framework != framework {
		return fmt.Errorf("framework is immutable: %w", ErrInvalid)
	}
	updated.Framework = framework
	if err := validateFrameworkImage(&updated); err != nil {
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
		return fmt.Errorf("update framework image: %w", ErrNotFound)
	}
	return nil
}

func (s *Store) DeleteFrameworkImage(ctx context.Context, framework string) error {
	if err := workerimage.ValidateFramework(framework); err != nil {
		return fmt.Errorf("delete framework image: %w: %w", ErrInvalid, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete framework image: %w", err)
	}
	defer tx.Rollback()
	if _, err := readFrameworkImage(ctx, tx, framework); err != nil {
		return err
	}
	if framework == DefaultWorkerFramework {
		return fmt.Errorf("default framework image cannot be deleted: %w", ErrConflict)
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM containers WHERE framework = ?`, framework).Scan(&count); err != nil {
		return fmt.Errorf("count framework references: %w", err)
	}
	if count != 0 {
		return fmt.Errorf("framework image is referenced: %w", ErrConflict)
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
func (s *Store) ConfigureFrameworkImage(ctx context.Context, image *FrameworkImage, overwrite bool) error {
	if err := validateFrameworkImage(image); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin configure framework image: %w", err)
	}
	defer tx.Rollback()
	current, err := readFrameworkImage(ctx, tx, image.Framework)
	switch {
	case errors.Is(err, ErrNotFound):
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
		return fmt.Errorf("framework image differs; explicit overwrite required: %w", ErrConflict)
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
