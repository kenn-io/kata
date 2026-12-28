package pgstore

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/testenv/pgenv"
)

// pgTestSlots bounds concurrent PostgreSQL tests across both package pgstore
// and package pgstore_test so parallelization stays well below the server's
// max_connections ceiling even when CI runs four packages concurrently.
var pgTestSlots = make(chan struct{}, 4)

// ParallelTestSlot marks t parallel and holds one concurrency slot across t
// and its cleanups. Tests that mutate package-level hooks or environment
// variables must stay serial and must not call this helper.
func ParallelTestSlot(t *testing.T) {
	t.Helper()
	t.Parallel()
	pgTestSlots <- struct{}{}
	// Registered first so the slot releases after the test's own store and
	// database cleanups complete.
	t.Cleanup(func() { <-pgTestSlots })
}

// defaultSchemaTemplate clones the default Kata schema for internal package
// pgstore tests that cannot import pgstoretest without an import cycle.
var defaultSchemaTemplate = pgenv.NewPostgresTemplate(func(ctx context.Context, dsn string) error {
	store, err := Open(ctx, dsn)
	if err != nil {
		return fmt.Errorf("install default schema: %w", err)
	}
	if err := store.Close(); err != nil {
		return fmt.Errorf("close schema installer: %w", err)
	}
	database, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open schema template: %w", err)
	}
	defer func() { _ = database.Close() }()
	if _, err := database.ExecContext(ctx,
		`DELETE FROM `+pgx.Identifier{DefaultSchema, "meta"}.Sanitize()+` WHERE key IN ('instance_uid', $1)`, //nolint:gosec // G202: sanitized default schema identifier.
		db.MetaKeyInstanceCreatedAt); err != nil {
		return fmt.Errorf("clear template instance identity: %w", err)
	}
	if _, err := database.ExecContext(ctx,
		`TRUNCATE `+pgx.Identifier{DefaultSchema, "projects"}.Sanitize()+` RESTART IDENTITY CASCADE`); err != nil {
		return fmt.Errorf("clear template system project: %w", err)
	}
	return nil
})
