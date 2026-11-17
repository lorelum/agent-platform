package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	apperr "github.com/lorelum/agent-platform/internal/apperr"
	environment "github.com/lorelum/agent-platform/internal/environment"
	taskenv "github.com/lorelum/agent-platform/internal/execution/environment"
	workerimage "github.com/lorelum/agent-platform/internal/image"
	"github.com/pressly/goose/v3"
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
	if err := s.CreateFrameworkImage(ctx, imageFor("pi", "baseline-v2.15")); err != nil {
		t.Fatal(err)
	}
	// Historical mappings remain readable, but cannot be written through the API.
	if _, err := s.db.Exec(`INSERT INTO framework_images(framework,repository,tag) VALUES('codex','ghcr.io/example/old-worker','baseline-v1.0')`); err != nil {
		t.Fatal(err)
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
	if err := s.UpdateFrameworkImage(ctx, "missing", imageFor("missing", "baseline-v2.16")); !errors.Is(err, apperr.ErrInvalid) {
		t.Fatalf("unsupported update: %v", err)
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
	cases := []*taskenv.FrameworkImage{nil, imageFor("codex", "baseline-v2.15"), imageFor("omp", "baseline-v2.15"), imageFor("unused-framework", "baseline-v2.15"), imageFor("PI", "baseline-v2.15"), imageFor("pi", "latest"), {Framework: "pi", Repository: "ghcr.io/user:password@host/worker", Tag: "baseline-v2.15"}}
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
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "bad", Name: "bad", Framework: "pi"}); !errors.Is(err, workerimage.ErrInvalid) {
		t.Fatalf("register corrupted image: %v", err)
	}
}

func TestContainerRegistrationPathsRequireMapping(t *testing.T) {
	ctx := context.Background()
	s := freshImageStore(t)
	if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "adopt", Name: "adopt", Framework: "pi", Status: "running"}); !errors.Is(err, workerimage.ErrFrameworkImageUnavailable) {
		t.Fatalf("adopt registration: %v", err)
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
			if err := s.RegisterEnvironment(ctx, &environment.Container{ID: "ref", Name: "ref", Framework: "pi", Status: status}); err != nil {
				t.Fatal(err)
			}
			if err := s.DeleteFrameworkImage(ctx, "pi"); !errors.Is(err, apperr.ErrConflict) {
				t.Fatalf("delete referenced: %v", err)
			}
		})
	}
}

// The registration mapping check and deletion reference check remain transactional.
func TestDeleteRacesContainerRegistration(t *testing.T) {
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
	if err := first.CreateFrameworkImage(ctx, imageFor("pi", "baseline-v2.15")); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	var registerErr, deleteErr error
	go func() {
		defer wg.Done()
		<-start
		registerErr = first.RegisterEnvironment(ctx, &environment.Container{ID: "retained-pi", Name: "retained-pi", Framework: "pi", Status: "running"})
	}()
	go func() { defer wg.Done(); <-start; deleteErr = second.DeleteFrameworkImage(ctx, "pi") }()
	close(start)
	wg.Wait()
	if registerErr == nil && deleteErr == nil {
		t.Fatal("both registration and image deletion committed")
	}
	var count int
	if err := first.db.QueryRow(`SELECT COUNT(*) FROM containers c LEFT JOIN framework_images i ON i.framework=c.framework WHERE i.framework IS NULL`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("registration committed without its mapping")
	}
}

func TestOfflineImageConfigurationConsentAndRecovery(t *testing.T) {
	ctx := context.Background()
	s := freshImageStore(t)
	image := imageFor("pi", "baseline-v2.15")
	for range 2 {
		if err := s.ConfigureFrameworkImage(ctx, image, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ConfigureFrameworkImage(ctx, imageFor("pi", "baseline-v2.16"), false); !errors.Is(err, apperr.ErrConflict) {
		t.Fatalf("overwrite without consent: %v", err)
	}
	got, err := s.GetFrameworkImage(ctx, "pi")
	if err != nil || got.Tag != "baseline-v2.15" {
		t.Fatalf("unexpected change: %+v %v", got, err)
	}
	if err := s.ConfigureFrameworkImage(ctx, imageFor("pi", "baseline-v2.16"), true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE framework_images SET tag='latest' WHERE framework='pi'`); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureFrameworkImage(ctx, image, false); !errors.Is(err, workerimage.ErrInvalid) {
		t.Fatalf("corrupt overwrite without consent: %v", err)
	}
	if err := s.ConfigureFrameworkImage(ctx, image, true); err != nil {
		t.Fatal(err)
	}
}
