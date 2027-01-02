package sqlitestore

import (
	"context"
	"database/sql"

	"go.kenn.io/kata/internal/db"
)

// FormerInstanceUIDs returns the identities retained by restores.
func (d *Store) FormerInstanceUIDs(ctx context.Context) ([]string, error) {
	return db.ReadFormerInstanceUIDs(ctx, d.readQ)
}

// ListFederationSpokeNames reads this hub's local display labels.
func (d *Store) ListFederationSpokeNames(ctx context.Context) (map[string]string, error) {
	return db.ReadFederationSpokeNames(ctx, d)
}

// SetFederationSpokeName atomically sets or clears a unique hub-local label.
func (d *Store) SetFederationSpokeName(ctx context.Context, uid, name string) error {
	return d.RetryTransient(ctx, func() error {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := lockSpokeNames(ctx, tx); err != nil {
			return err
		}
		if err := db.WriteFederationSpokeName(ctx, tx, uid, name); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// lockSpokeNames mirrors the PostgreSQL lock call sites. SQLite already
// serializes writers on one connection, so the zero-row update only reserves
// the writer before the uniqueness read.
func lockSpokeNames(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `UPDATE meta SET value=value WHERE 0`)
	return err
}
