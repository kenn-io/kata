package sqlitestore

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/kata/internal/db"
)

// inPlaceUpgrades rebuild tables whose canonical DDL changed, drop retired
// indexes, then add canonical tables and canonical indexes. A table is added
// only when it starts empty. A rebuilt table keeps every row, its
// AUTOINCREMENT high-water mark, and each of its indexes that is still
// canonical. An index that a later step drops is no longer canonical, so an
// upgrade that runs both steps never creates it.
var inPlaceUpgrades = []struct {
	From, To      int
	Tables        []string
	Indexes       []string
	DropIndexes   []string
	RebuildTables []string
}{
	{41, 42, nil, []string{"idx_issues_project_created", "idx_issues_created"}, nil, nil},
	{42, 43, nil, []string{"idx_events_resolved_issue_uid"}, nil, nil},
	{43, 44, nil, []string{"idx_events_reset_from"}, nil, nil},
	{44, 45, nil, []string{"idx_issues_uid_prefix", "idx_issues_project_uid_prefix"}, nil, nil},
	{45, 46, nil, []string{"idx_issues_project_ready_priority", "idx_issues_ready_priority"}, nil, nil},
	{46, 47, nil, []string{"idx_issues_ready_updated"}, nil, nil},
	{47, 48, nil, []string{"idx_events_moved_from_id"}, nil, nil},
	{48, 49, nil, []string{"idx_events_cron_run_uid"}, nil, nil},
	{49, 50, []string{"mcp_event_subscriptions"}, []string{"idx_mcp_event_subscriptions_due", "idx_mcp_event_subscriptions_principal_callback", "idx_mcp_event_subscriptions_ended"}, nil, nil},
	{50, 51, nil, []string{"idx_events_issue_uid_id"}, []string{"idx_events_resolved_issue_uid"}, nil},
	{51, 52, nil, nil, nil, nil},
	{52, 53, nil, []string{"idx_events_project_moves"}, nil, nil},
	{53, 54, nil, nil, nil, nil},
	{54, 55, nil, nil, nil, nil},
	{55, 56, nil, nil, nil, nil},
	{56, 57, nil, nil, nil, []string{"cron_runs"}},
}

// UpgradesInPlace reports whether in-place steps reach the current schema.
func UpgradesInPlace(version int) bool {
	current := db.CurrentSchemaVersion()
	if version >= current {
		return false
	}
	for _, step := range inPlaceUpgrades {
		if step.From == version {
			if step.To <= version || step.To > current {
				return false
			}
			version = step.To
		}
	}
	return version == current
}

// UpgradeInPlace adds canonical tables and indexes and stamps their version
// atomically.
// The caller must hold the source's cutover lock.
func UpgradeInPlace(ctx context.Context, path string) error {
	sdb, err := sql.Open("sqlite", fmt.Sprintf("file:%s?mode=rw&_txlock=immediate&_pragma=busy_timeout(%d)", sqliteURIPath(path), sqliteBusyTimeout.Milliseconds()))
	if err != nil {
		return fmt.Errorf("open index upgrade: %w", err)
	}
	defer func() { _ = sdb.Close() }()
	s := &Store{DB: sdb}
	return s.RetryTransient(ctx, func() error {
		tx, err := sdb.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin index upgrade: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		var version int
		if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version); err != nil {
			return fmt.Errorf("read index upgrade version: %w", err)
		}
		if version == db.CurrentSchemaVersion() {
			return nil
		}
		if !UpgradesInPlace(version) {
			return fmt.Errorf("no in-place upgrade path from schema_version %d to %d", version, db.CurrentSchemaVersion())
		}
		tables, indexes, err := canonicalSQL(ctx)
		if err != nil {
			return err
		}
		// retired holds every index any remaining step drops, regardless of
		// order. This assumes no step re-adds a name an earlier step dropped;
		// such a step would be skipped here and the index never created.
		retired := map[string]bool{}
		for _, step := range inPlaceUpgrades {
			if step.From >= version {
				for _, name := range step.DropIndexes {
					retired[name] = true
				}
			}
		}
		skipped := map[string]bool{}
		for _, step := range inPlaceUpgrades {
			if step.From < version {
				continue
			}
			for _, name := range step.RebuildTables {
				if err := rebuildTable(ctx, tx, name, tables, indexes); err != nil {
					return err
				}
			}
			for _, name := range step.DropIndexes {
				if skipped[name] {
					continue
				}
				if _, err := tx.ExecContext(ctx, `DROP INDEX `+name); err != nil {
					return fmt.Errorf("drop index %s: %w", name, err)
				}
			}
			for _, name := range step.Tables {
				ddl, ok := tables[name]
				if !ok {
					return fmt.Errorf("canonical table %s is missing", name)
				}
				if _, err := tx.ExecContext(ctx, ddl); err != nil {
					return fmt.Errorf("add table %s: %w", name, err)
				}
			}
			for _, name := range step.Indexes {
				if retired[name] {
					skipped[name] = true
					continue
				}
				ddl, ok := indexes[name]
				if !ok {
					return fmt.Errorf("canonical index %s is missing", name)
				}
				if _, err := tx.ExecContext(ctx, ddl); err != nil {
					return fmt.Errorf("add index %s: %w", name, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=? WHERE key='schema_version'`, db.CurrentSchemaVersion()); err != nil {
			return fmt.Errorf("stamp index upgrade: %w", err)
		}
		return tx.Commit()
	})
}

// rebuildTable replaces name with its canonical DDL, keeping all rows, the
// AUTOINCREMENT sequence, and the table's indexes that are still canonical.
// No other table references a rebuilt table, so renaming it aside is safe.
func rebuildTable(ctx context.Context, tx *sql.Tx, name string, tables, indexes map[string]string) error {
	ddl, ok := tables[name]
	if !ok {
		return fmt.Errorf("canonical table %s is missing", name)
	}
	rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND tbl_name=? AND sql IS NOT NULL ORDER BY name`, name)
	if err != nil {
		return fmt.Errorf("list indexes of %s: %w", name, err)
	}
	var existing []string
	for rows.Next() {
		var index string
		if err := rows.Scan(&index); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read index of %s: %w", name, err)
		}
		existing = append(existing, index)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("list indexes of %s: %w", name, err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list indexes of %s: %w", name, err)
	}
	old := name + "_pre_upgrade"
	for _, index := range existing {
		if _, err := tx.ExecContext(ctx, `DROP INDEX `+index); err != nil {
			return fmt.Errorf("drop index %s: %w", index, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE `+name+` RENAME TO `+old); err != nil {
		return fmt.Errorf("rename table %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("rebuild table %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+name+` SELECT * FROM `+old); err != nil { //nolint:gosec // name comes from the fixed inPlaceUpgrades list; no value enters SQL.
		return fmt.Errorf("copy rows of %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name=?`, name); err != nil {
		return fmt.Errorf("reset sequence of %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sqlite_sequence(name, seq) SELECT ?, seq FROM sqlite_sequence WHERE name=?`, name, old); err != nil {
		return fmt.Errorf("copy sequence of %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE `+old); err != nil {
		return fmt.Errorf("drop old %s: %w", name, err)
	}
	for _, index := range existing {
		indexDDL, ok := indexes[index]
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, indexDDL); err != nil {
			return fmt.Errorf("recreate index %s: %w", index, err)
		}
	}
	return nil
}

// canonicalSQL reads the canonical schema's table and index DDL by name.
func canonicalSQL(ctx context.Context) (tables, indexes map[string]string, err error) {
	canonical, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, nil, fmt.Errorf("open canonical schema: %w", err)
	}
	defer func() { _ = canonical.Close() }()
	canonical.SetMaxOpenConns(1)
	if _, err := canonical.ExecContext(ctx, schemaSQL); err != nil {
		return nil, nil, fmt.Errorf("create canonical schema: %w", err)
	}
	rows, err := canonical.QueryContext(ctx, `SELECT type,name,sql FROM sqlite_master WHERE type IN ('table','index') AND sql IS NOT NULL`)
	if err != nil {
		return nil, nil, fmt.Errorf("read canonical schema: %w", err)
	}
	defer func() { _ = rows.Close() }()
	tables, indexes = map[string]string{}, map[string]string{}
	for rows.Next() {
		var kind, name, statement string
		if err := rows.Scan(&kind, &name, &statement); err != nil {
			return nil, nil, fmt.Errorf("read canonical schema entry: %w", err)
		}
		if kind == "table" {
			tables[name] = statement
		} else {
			indexes[name] = statement
		}
	}
	return tables, indexes, rows.Err()
}
