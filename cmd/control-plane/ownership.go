package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"io"
	"os"
	"time"
)

func runOwnershipCommand(ctx context.Context, args []string, out io.Writer) (bool, error) {
	if len(args) == 0 || (args[0] != "resources-inventory" && args[0] != "resources-migrate") {
		return false, nil
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(out)
	db := fs.String("db", "", "explicit offline database; stop CP and back up first")
	mapping := fs.String("mapping", "", "non-secret stable-ID mappings and verified original catalog bytes")
	if err := fs.Parse(args[1:]); err != nil {
		return true, err
	}
	if *db == "" || fs.NArg() != 0 || (args[0] == "resources-migrate" && *mapping == "") {
		return true, fmt.Errorf("explicit offline inputs required: %w", apperr.ErrInvalid)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	store, err := sqlite.Open(ctx, *db)
	if err != nil {
		return true, err
	}
	defer store.Close()
	if args[0] == "resources-inventory" {
		inventory, err := store.OwnershipInventory(ctx)
		if err != nil {
			return true, err
		}
		return true, json.NewEncoder(out).Encode(inventory)
	}
	file, err := os.Open(*mapping)
	if err != nil {
		return true, err
	}
	defer file.Close()
	decoder := json.NewDecoder(io.LimitReader(file, 16<<20))
	decoder.DisallowUnknownFields()
	var input sqlite.OwnershipMapping
	if err := decoder.Decode(&input); err != nil {
		return true, fmt.Errorf("decode ownership mapping: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return true, fmt.Errorf("one ownership mapping document required: %w", apperr.ErrInvalid)
	}
	if err := store.MigrateOwnership(ctx, input); err != nil {
		return true, err
	}
	_, err = fmt.Fprintln(out, "resource mapping completed; password cutover and joint isolation acceptance still required")
	return true, err
}
