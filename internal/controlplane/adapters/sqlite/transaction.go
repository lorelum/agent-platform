package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"
)

// errImmediateBusy is set only before any admission reads or writes. Commit
// failures must never be classified as a safe-to-retry reservation failure.
var errImmediateBusy = errors.New("sqlite write reservation unavailable")

// withImmediateTx reserves the writer before reading. Only BEGIN is retried;
// validation, writes and COMMIT run once on the same connection.
func (s *Store) withImmediateTx(ctx context.Context, fn func(q queryer) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
		}
		return fmt.Errorf("acquire connection: %w", err)
	}
	var busyTimeout int
	active, changedTimeout, discard := false, false, false
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if active && !discard {
			if _, rollbackErr := conn.ExecContext(cleanup, "ROLLBACK"); rollbackErr != nil {
				err = errors.Join(err, fmt.Errorf("rollback immediate transaction: %w", rollbackErr))
				discard = true
			}
		}
		if changedTimeout && !discard {
			if _, restoreErr := conn.ExecContext(cleanup, fmt.Sprintf("PRAGMA busy_timeout=%d", busyTimeout)); restoreErr != nil {
				err = errors.Join(err, fmt.Errorf("restore busy timeout: %w", restoreErr))
				discard = true
			}
		}
		if discard {
			// Raw's ErrBadConn removes the physical connection from the pool;
			// Close alone would return a possibly active transaction to it.
			if dropErr := conn.Raw(func(any) error { return driver.ErrBadConn }); dropErr != nil && !errors.Is(dropErr, driver.ErrBadConn) && !errors.Is(dropErr, sql.ErrConnDone) {
				err = errors.Join(err, fmt.Errorf("discard transaction connection: %w", dropErr))
			}
		}
		if closeErr := conn.Close(); closeErr != nil && !errors.Is(closeErr, sql.ErrConnDone) {
			err = errors.Join(err, fmt.Errorf("close transaction connection: %w", closeErr))
		}
	}()
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
		}
		return fmt.Errorf("read busy timeout: %w", err)
	}
	// SQLite's default busy handler does not promptly observe cancellation.
	// Keep its existing wait budget, but wait in Go before the transaction starts.
	changedTimeout = true
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
		}
		return fmt.Errorf("disable connection busy handler: %w", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(busyTimeout)*time.Millisecond)
	defer cancel()
	var tick *time.Ticker
	defer func() {
		if tick != nil {
			tick.Stop()
		}
	}()
	for {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
		}
		if tick != nil && waitCtx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, waitCtx.Err())
		}
		_, beginErr := conn.ExecContext(ctx, "BEGIN IMMEDIATE")
		if beginErr == nil {
			active = true
			if busyTimeout > 0 && waitCtx.Err() != nil {
				return fmt.Errorf("%w: %w", errImmediateBusy, waitCtx.Err())
			}
			break
		}
		var coded interface{ Code() int }
		if !errors.As(beginErr, &coded) || coded.Code() != 5 {
			// A canceled Exec can have executed BEGIN before reporting its
			// context error. Never return that connection to the pool.
			discard = true
			if ctx.Err() != nil {
				return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
			}
			return fmt.Errorf("begin immediate: %w", beginErr)
		}
		if tick == nil {
			tick = time.NewTicker(10 * time.Millisecond)
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("%w: %w", errImmediateBusy, waitCtx.Err())
		case <-tick.C:
		}
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", busyTimeout)); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: %w", errImmediateBusy, ctx.Err())
		}
		return fmt.Errorf("restore transaction busy timeout: %w", err)
	}
	changedTimeout = false
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errImmediateBusy, err)
	}
	if err := fn(conn); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit immediate transaction (result unconfirmed): %w", err)
	}
	active = false
	return nil
}
