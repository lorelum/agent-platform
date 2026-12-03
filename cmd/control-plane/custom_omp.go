package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/lorelum/agent-platform/internal/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/apperr"
	"github.com/lorelum/agent-platform/internal/assembly/agentconfig"
)

func runCustomOMPCommand(ctx context.Context, args []string, input io.Reader) (bool, error) {
	if len(args) == 0 || args[0] != "custom-omp-grant" {
		return false, nil
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	db := flags.String("db", "", "offline control plane database (stop CP and back up first)")
	environment := flags.String("environment", "", "existing environment ID")
	if err := flags.Parse(args[1:]); err != nil {
		return true, err
	}
	if *db == "" || *environment == "" || flags.NArg() != 0 {
		return true, fmt.Errorf("explicit db and environment required: %w", apperr.ErrInvalid)
	}
	raw, err := io.ReadAll(io.LimitReader(input, agentconfig.CustomOMPMaxProjection+1))
	if err != nil {
		return true, fmt.Errorf("read custom OMP bundle: %w", err)
	}
	bundle, err := agentconfig.ParseCustomOMPBundle(raw)
	if err != nil {
		return true, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	store, err := sqlite.Open(ctx, *db)
	if err != nil {
		return true, err
	}
	defer store.Close()
	return true, store.GrantCustomOMP(ctx, *environment, bundle)
}
