package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// inPlaceRebuilds maps a step's From version to a table rebuild that runs after
// the step's drops and additions. A rebuild is for a change SQLite cannot make
// in place, such as removing an inline UNIQUE.
var inPlaceRebuilds = map[int]func(context.Context, *sql.Tx, map[string]string, map[string]string) error{
	70: rebuildIssueSyncBindings,
	73: rebuildSearchIndexes,
}

// rebuildSearchIndexes replaces the full-text tables and their triggers with
// the canonical ones, which index folded text, and refills them.
func rebuildSearchIndexes(ctx context.Context, tx *sql.Tx, tablesAndTriggers, _ map[string]string) error {
	triggers := []string{
		"issues_ai_fts", "issues_au_fts", "issues_ad_fts",
		"comments_ai_fts", "comments_au_fts", "comments_ad_fts",
		"events_ai_close_fts", "events_ad_close_fts",
	}
	tables := []string{"issues_fts", "comments_fts", "close_messages_fts"}
	for _, name := range triggers {
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER `+name); err != nil {
			return fmt.Errorf("rebuild search indexes: drop %s: %w", name, err)
		}
	}
	for _, name := range tables {
		if _, err := tx.ExecContext(ctx, `DROP TABLE `+name); err != nil {
			return fmt.Errorf("rebuild search indexes: drop %s: %w", name, err)
		}
	}
	for _, name := range append(tables, triggers...) {
		ddl, ok := tablesAndTriggers[name]
		if !ok {
			return fmt.Errorf("rebuild search indexes: canonical %s is missing", name)
		}
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("rebuild search indexes: create %s: %w", name, err)
		}
	}
	for _, statement := range []string{
		`INSERT INTO issues_fts(rowid, title, body) SELECT id, kata_fold(title), kata_fold(body) FROM issues`,
		`INSERT INTO comments_fts(rowid, body) SELECT id, kata_fold(body) FROM comments`,
		`INSERT INTO close_messages_fts(rowid, message)
 SELECT id, kata_fold(json_extract(payload, '$.message')) FROM events
 WHERE type = 'issue.closed' AND json_type(payload, '$.message') = 'text'
   AND json_extract(payload, '$.message') <> ''`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("rebuild search indexes: %w", err)
		}
	}
	return nil
}

const issueSyncBindingColumns = `id, project_id, provider, source_key, remote_id, display_name, config_json, enabled, interval_seconds, last_cursor_at, created_at, updated_at`

// rebuildIssueSyncBindings replaces the one-binding-per-project table
// with the canonical one, keeping every row and id. The upgrade connection
// leaves foreign keys off, so dropping the parent neither cascades into
// issue_sync_status nor rewrites its reference. The caller's transaction rolls
// all of it back on error. The generic rebuildTable renames the old table and
// refuses referenced tables because renaming would rewrite those references.
func rebuildIssueSyncBindings(ctx context.Context, tx *sql.Tx, tablesAndTriggers, indexes map[string]string) error {
	var foreignKeys int
	if err := tx.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		return fmt.Errorf("read foreign key mode: %w", err)
	}
	if foreignKeys != 0 {
		return errors.New("rebuild issue_sync_bindings: foreign keys must be off so issue_sync_status survives the drop")
	}
	var highWater sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name='issue_sync_bindings'`).Scan(&highWater); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read issue_sync_bindings id high-water mark: %w", err)
	}
	statements := []string{
		`CREATE TEMP TABLE previous_issue_sync_bindings AS SELECT ` + issueSyncBindingColumns + ` FROM issue_sync_bindings`,
		`DROP TABLE issue_sync_bindings`,
		tablesAndTriggers["issue_sync_bindings"],
		`INSERT INTO issue_sync_bindings(` + issueSyncBindingColumns + `) SELECT ` + issueSyncBindingColumns + ` FROM previous_issue_sync_bindings`,
		`DROP TABLE previous_issue_sync_bindings`,
		indexes["idx_issue_sync_bindings_identity"],
		indexes["idx_issue_sync_bindings_provider"],
		indexes["idx_issue_sync_bindings_due"],
		tablesAndTriggers["trg_issue_sync_identity_immutable"],
	}
	for _, statement := range statements {
		if statement == "" {
			return errors.New("rebuild issue_sync_bindings: canonical definition is missing")
		}
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("rebuild issue_sync_bindings: %w", err)
		}
	}
	if highWater.Valid {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name='issue_sync_bindings'`); err != nil {
			return fmt.Errorf("reset issue_sync_bindings id high-water mark: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_sequence(name, seq) VALUES('issue_sync_bindings', ?)`, highWater.Int64); err != nil {
			return fmt.Errorf("restore issue_sync_bindings id high-water mark: %w", err)
		}
	}
	return checkIssueSyncBindingKeys(ctx, tx)
}

// checkIssueSyncBindingKeys fails the upgrade when the rebuilt table or its
// status rows reference a missing parent.
func checkIssueSyncBindingKeys(ctx context.Context, tx *sql.Tx) error {
	for _, table := range []string{"issue_sync_bindings", "issue_sync_status"} {
		rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check(`+table+`)`)
		if err != nil {
			return fmt.Errorf("check %s foreign keys: %w", table, err)
		}
		violated := rows.Next()
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("check %s foreign keys: %w", table, err)
		}
		if violated {
			return fmt.Errorf("check %s foreign keys: violation after issue_sync_bindings rebuild", table)
		}
	}
	return nil
}

// retiredIndexes holds every index a remaining step drops, regardless of order.
// This assumes no step re-adds a name an earlier step dropped; such a step
// would be skipped by the caller and the index never created.
func retiredIndexes(version int) map[string]bool {
	retired := map[string]bool{}
	for _, step := range inPlaceUpgrades {
		if step.From >= version {
			for _, name := range step.DropIndexes {
				retired[name] = true
			}
		}
	}
	return retired
}
