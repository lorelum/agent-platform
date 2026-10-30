package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/environment"
	taskenv "github.com/lorelum/agent-platform/internal/execution/environment"
	"github.com/lorelum/agent-platform/internal/image"
)

// workerImageOptions is deliberately limited to offline image initialization /
// recovery. It does not initialize Kubernetes, runtime, auth, or an HTTP server.
type workerImageOptions struct {
	flags                          *flag.FlagSet
	framework, repository, tag, db string
	overwrite                      bool
}

func registerWorkerImageFlags(fs *flag.FlagSet) *workerImageOptions {
	o := &workerImageOptions{flags: fs}
	fs.StringVar(&o.framework, "configure-worker-image", "", "offline initialization/recovery: framework ID (runs ALL pending DB migrations; stop CP and back up DB first)")
	fs.StringVar(&o.repository, "image-repository", "", "worker repository without tag/digest")
	fs.StringVar(&o.tag, "image-tag", "", "immutable baseline-vX.Y release tag")
	fs.StringVar(&o.db, "db", "", "explicit DB path for offline worker-image configuration")
	fs.BoolVar(&o.overwrite, "overwrite-worker-image", false, "explicitly replace an existing different worker image")
	return o
}

func (o *workerImageOptions) requested() bool {
	selected := o.framework != "" || o.repository != "" || o.tag != "" || o.db != "" || o.overwrite
	if o.flags != nil {
		o.flags.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "configure-worker-image", "image-repository", "image-tag", "db", "overwrite-worker-image":
				selected = true
			}
		})
	}
	return selected
}

func configureWorkerImage(ctx context.Context, o *workerImageOptions, output io.Writer) error {
	if o.framework == "" || o.repository == "" || o.tag == "" || o.db == "" {
		return fmt.Errorf("configure-worker-image, image-repository, image-tag and db are all required: %w", apperr.ErrInvalid)
	}
	// Reject bad input before Open, which runs every pending migration.
	if err := workerimage.ValidateFramework(o.framework); err != nil {
		return fmt.Errorf("framework: %w", err)
	}
	if err := workerimage.Validate(o.repository, o.tag); err != nil {
		return fmt.Errorf("image: %w", err)
	}
	opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	store, err := sqlite.Open(opCtx, o.db)
	if err != nil {
		return fmt.Errorf("open image configuration DB (all pending migrations): %w", err)
	}
	defer store.Close()
	if err := store.ConfigureFrameworkImage(opCtx, &taskenv.FrameworkImage{Framework: o.framework, Repository: o.repository, Tag: o.tag}, o.overwrite); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(output, "worker image configured: %s = %s:%s (DB migrations applied; no runtime or network started)\n", o.framework, o.repository, o.tag); err != nil {
		return fmt.Errorf("write result: %w", err)
	}
	return nil
}

// Resident candidates are admitted by authenticated API after startup. Legacy
// residents remain untouched until facts and an explicit maintenance switch.
// Non-resident framework mappings retain their existing validation.
func validateWorkerImages(ctx context.Context, store *sqlite.Store) error {
	containers, err := store.ListContainers(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{"codex": true}
	for _, c := range containers {
		if environment.IsResidentAgent(c.Framework) || seen[c.Framework] {
			continue
		}
		if _, err := store.GetFrameworkImage(ctx, c.Framework); err != nil {
			return fmt.Errorf("container %s framework image: %w", c.ID, err)
		}
		seen[c.Framework] = true
	}
	return nil
}
