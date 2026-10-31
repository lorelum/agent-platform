package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	apperr "github.com/lorelum/agent-platform/internal/apperr"
	controlplane "github.com/lorelum/agent-platform/internal/controlplane"
	environment "github.com/lorelum/agent-platform/internal/environment"
	taskenv "github.com/lorelum/agent-platform/internal/execution/environment"
	workerimage "github.com/lorelum/agent-platform/internal/image"
	"github.com/pressly/goose/v3"
	"path/filepath"
	"sync"
	"testing"
)

func freshImageStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "images.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func imageFor(framework, tag string) *taskenv.FrameworkImage {
	return &taskenv.FrameworkImage{Framework: framework, Repository: "ghcr.io/example/" + framework + "-worker", Tag: tag}
}

func TestFrameworkImagesMigrationNoSeed(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrationsFS)
	if err := goose.SetDialect("sqlite"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpTo(db, "migrations", 9); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO containers(id,name,framework,status) VALUES('existing','existing','codex','released')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		images, err := s.ListFrameworkImages(ctx)
		if err != nil || len(images) != 0 {
			t.Fatalf("unexpected seed: %+v %v", images, err)
		}
		if _, err := s.GetContainer(ctx, "existing"); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFrameworkImagesCRUD(t *testing.T) {
	ctx := context.Background()
	s := freshImageStore(t)
	images, err := s.ListFrameworkImages(ctx)
	if err != nil || images == nil || len(images) != 0 {
		t.Fatalf("empty list: %#v %v", images, err)
	}
	for _, framework := range []string{"pi", "codex"} {
		if err := s.CreateFrameworkImage(ctx, imageFor(framework, "baseline-v2.15")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CreateFrameworkImage(ctx, imageFor("pi", "baseline-v2.15")); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	images, err = s.ListFrameworkImages(ctx)
	if err != nil || len(images) != 2 || images[0].Framework != "codex" || images[1].Framework != "pi" || images[0].UpdatedAt == "" {
		t.Fatalf("sorted list: %+v %v", images, err)
	}
	if err := s.UpdateFrameworkImage(ctx, "pi", imageFor("pi", "baseline-v2.16")); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetFrameworkImage(ctx, "pi")
	if err != nil || got.Tag != "baseline-v2.16" {
		t.Fatalf("get: %+v %v", got, err)
	}
	same := got
	same.UpdatedAt = ""
	if err := s.db.QueryRow(`SELECT updated_at FROM framework_images WHERE framework='pi'`).Scan(&same.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateFrameworkImage(ctx, "pi", imageFor("pi", "baseline-v2.16")); err != nil {
		t.Fatal(err)
	}
	if again, err := s.GetFrameworkImage(ctx, "pi"); err != nil || again.UpdatedAt != same.UpdatedAt {
		t.Fatalf("same-value update refreshed timestamp: %+v %v", again, err)
	}
	if err := s.UpdateFrameworkImage(ctx, "missing", imageFor("missing", "baseline-v2.16")); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("update missing: %v", err)
	}
	if err := s.DeleteFrameworkImage(ctx, "pi"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetFrameworkImage(ctx, "pi"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("get deleted: %v", err)
	}
	if err := s.DeleteFrameworkImage(ctx, "pi"); !errors.Is(err, apperr.ErrNotFound) {
		t.Fatalf("delete missing: %v", err)
	}
}

func TestFrameworkImageRejectsInvalidValuesAndCorruption(t *testing.T) {
	ctx := context.Background()
	s := freshImageStore(t)
	cases := []*taskenv.FrameworkImage{nil, imageFor("PI", "baseline-v2.15"), imageFor("pi", "latest"), {Framework: "pi", Repository: "ghcr.io/user:password@host/worker", Tag: "baseline-v2.15"}}
	for _, image := range cases {
		if err := s.CreateFrameworkImage(ctx, image); !errors.Is(err, apperr.ErrInvalid) {
			t.Fatalf("invalid %+v: %v", image, err)
		}
	}
	if err := s.CreateFrameworkImage(ctx, imageFor("pi", "baseline-v2.15")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE framework_images SET tag='latest' WHERE framework='pi'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetFrameworkImage(ctx, "pi"); !errors.Is(err, workerimage.ErrInvalid) {
		t.Fatalf("corruption: %v", err)
	}
	if err := s.CreateContainer(ctx, &controlplane.RegisterEnvironmentInput{Container: environment.Container{ID: "bad", Name: "bad", Framework: "pi"}}); !errors.Is(err, workerimage.ErrInvalid) {
		t.Fatalf("register corrupted image: %v", err)
	}
}

func TestContainerRegistrationPathsRequireMapping(t *testing.T) {
	ctx := context.Background()
	s := freshImageStore(t)
	if err := s.CreateContainer(ctx, &controlplane.RegisterEnvironmentInput{Container: environment.Container{ID: "adopt", Name: "adopt", Framework: "pi", Status: "running"}}); !errors.Is(err, workerimage.ErrFrameworkImageUnavailable) {
		t.Fatalf("adopt registration: %v", err)
	}
	if _, _, err := s.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: environment.Container{ID: "create", Name: "create", Framework: "pi"}}, "key", "hash", 0); !errors.Is(err, workerimage.ErrFrameworkImageUnavailable) {
		t.Fatalf("create registration: %v", err)
	}
	rows, err := s.ListContainers(ctx)
	if err != nil || len(rows) != 0 {
		t.Fatalf("orphan registrations: %+v %v", rows, err)
	}
}

func TestReferencedImageCannotBeDeletedInAnyContainerState(t *testing.T) {
	for _, status := range []string{"creating", "running", "released", "failed", "deleting"} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			s := freshImageStore(t)
			if err := s.CreateFrameworkImage(ctx, imageFor("pi", "baseline-v2.15")); err != nil {
				t.Fatal(err)
			}
			if err := s.CreateContainer(ctx, &controlplane.RegisterEnvironmentInput{Container: environment.Container{ID: "ref", Name: "ref", Framework: "pi", Status: status}}); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteFrameworkImage(ctx, "pi"); !errors.Is(err, apperr.ErrConflict) {
				t.Fatalf("delete referenced: %v", err)
			}
		})
	}
}

// Separate DB handles, competing actual writes: both creation and the registration
// method used by AdoptExisting must never commit an orphan. A BUSY snapshot may
// reject a contender; success for both sides is forbidden, not promised.
func TestDeleteRacesContainerRegistration(t *testing.T) {
	for _, registration := range []string{"create", "adopt"} {
		t.Run(registration, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "race.db")
			first, err := Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			second, err := Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			defer second.Close()
			for i := range 24 {
				framework := fmt.Sprintf("test-%d", i)
				id := framework
				if err := first.CreateFrameworkImage(ctx, imageFor(framework, "baseline-v2.15")); err != nil {
					t.Fatal(err)
				}
				start := make(chan struct{})
				var wg sync.WaitGroup
				wg.Add(2)
				var createErr, deleteErr error
				go func() {
					defer wg.Done()
					<-start
					c := &environment.Container{ID: id, Name: id, Framework: framework}
					if registration == "create" {
						_, _, createErr = first.CreateContainerIdempotent(ctx, &controlplane.CreateEnvironmentInput{Container: *c}, "", "", 0)
					} else {
						c.Status = "running"
						createErr = first.CreateContainer(ctx, &controlplane.RegisterEnvironmentInput{Container: *c})
					}
				}()
				go func() { defer wg.Done(); <-start; deleteErr = second.DeleteFrameworkImage(ctx, framework) }()
				close(start)
				wg.Wait()
				if createErr == nil && deleteErr == nil {
					t.Fatal("both registration and image deletion committed")
				}
				var count int
				if err := first.db.QueryRow(`SELECT COUNT(*) FROM containers c LEFT JOIN framework_images i ON i.framework=c.framework WHERE i.framework IS NULL`).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count != 0 {
					t.Fatalf("orphan after %s race", registration)
				}
				if createErr == nil {
					if _, err := first.GetContainer(ctx, id); err != nil {
						t.Fatal(err)
					}
				}
				if deleteErr == nil {
					if _, err := first.GetFrameworkImage(ctx, framework); !errors.Is(err, apperr.ErrNotFound) {
						t.Fatalf("deleted mapping: %v", err)
					}
				}
			}
		})
	}
}

func TestOfflineImageConfigurationConsentAndRecovery(t *testing.T) {
	ctx := context.Background()
	s := freshImageStore(t)
	image := imageFor("codex", "baseline-v2.15")
	for range 2 {
		if err := s.ConfigureFrameworkImage(ctx, image, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ConfigureFrameworkImage(ctx, imageFor("codex", "baseline-v2.16"), false); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("overwrite without consent: %v", err)
	}
	got, err := s.GetFrameworkImage(ctx, "codex")
	if err != nil || got.Tag != "baseline-v2.15" {
		t.Fatalf("unexpected change: %+v %v", got, err)
	}
	if err := s.ConfigureFrameworkImage(ctx, imageFor("codex", "baseline-v2.16"), true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE framework_images SET tag='latest' WHERE framework='codex'`); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureFrameworkImage(ctx, image, false); !errors.Is(err, workerimage.ErrInvalid) {
		t.Fatalf("corrupt overwrite without consent: %v", err)
	}
	if err := s.ConfigureFrameworkImage(ctx, image, true); err != nil {
		t.Fatal(err)
	}
}
