package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/accounts"
	"github.com/lorelum/agent-platform/internal/controlplane/adapters/sqlite"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"io"
	"strings"
	"time"
)

// These offline commands need deployment access to the DB and no HTTP, runtime,
// Kubernetes or management Bearer. Stop CP first; restart discards all cookies.
func runAccountCommand(ctx context.Context, args []string, input io.Reader, output io.Writer) (bool, error) {
	if len(args) == 0 || (args[0] != "accounts-init" && args[0] != "accounts-recover") {
		return false, nil
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(output)
	db := fs.String("db", "", "explicit offline DB path (stop CP and back up DB first)")
	var name string
	if args[0] == "accounts-init" {
		fs.StringVar(&name, "username", "", "initial administrator username")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return true, err
	}
	if *db == "" || fs.NArg() != 0 || (args[0] == "accounts-init" && name == "") {
		return true, fmt.Errorf("explicit db and initialization username required: %w", apperr.ErrInvalid)
	}
	if args[0] == "accounts-init" {
		if err := accounts.ValidateUsername(name); err != nil {
			return true, err
		}
	}
	// Password is read only from stdin, never flags, output or environment logging.
	// Allow up to 3-byte UTF-8 BOM + 72-byte max password + CRLF + 1 overflow byte.
	raw, err := io.ReadAll(io.LimitReader(input, 78))
	if err != nil {
		return true, fmt.Errorf("read password stdin: %w", err)
	}
	password := strings.TrimPrefix(strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r"), "\ufeff")
	opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	store, err := sqlite.Open(opCtx, *db)
	if err != nil {
		return true, err
	}
	defer store.Close()
	service, err := accounts.New(store)
	if err != nil {
		return true, err
	}
	if args[0] == "accounts-init" {
		_, err = service.Initialize(opCtx, name, password)
	} else {
		err = service.Recover(opCtx, password)
	}
	if err != nil {
		return true, err
	}
	if _, err = fmt.Fprintln(output, "account operation completed; restart CP before accepting requests"); err != nil {
		return true, fmt.Errorf("write account result: %w", err)
	}
	return true, nil
}
