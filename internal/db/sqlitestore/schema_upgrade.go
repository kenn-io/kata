package sqlitestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
)

// inPlaceUpgrades drop retired indexes, rebuild changed tables, install
// canonical tables and triggers, run statements (including backfills),
// and add canonical indexes. A rebuilt table keeps every row, its
// AUTOINCREMENT high-water mark, and each of its indexes that is still
// canonical. An index that a later step drops is no longer canonical, so an
// upgrade that runs both steps never creates it.
var inPlaceUpgrades = []struct {
	From, To          int
	TablesAndTriggers []string
	Indexes           []string
	DropIndexes       []string
	Statements        []string
	RebuildTables     []string
}{
	{41, 42, nil, []string{"idx_issues_project_created", "idx_issues_created"}, nil, nil, nil},
	{42, 43, nil, []string{"idx_events_resolved_issue_uid"}, nil, nil, nil},
	{43, 44, nil, []string{"idx_events_reset_from"}, nil, nil, nil},
	{44, 45, nil, []string{"idx_issues_uid_prefix", "idx_issues_project_uid_prefix"}, nil, nil, nil},
	{45, 46, nil, []string{"idx_issues_project_ready_priority", "idx_issues_ready_priority"}, nil, nil, nil},
	{46, 47, nil, []string{"idx_issues_ready_updated"}, nil, nil, nil},
	{47, 48, nil, []string{"idx_events_moved_from_id"}, nil, nil, nil},
	{48, 49, nil, []string{"idx_events_cron_run_uid"}, nil, nil, nil},
	{49, 50, []string{"mcp_event_subscriptions"}, []string{"idx_mcp_event_subscriptions_due", "idx_mcp_event_subscriptions_principal_callback", "idx_mcp_event_subscriptions_ended"}, nil, nil, nil},
	{50, 51, nil, []string{"idx_events_issue_uid_id"}, []string{"idx_events_resolved_issue_uid"}, nil, nil},
	{51, 52, nil, nil, nil, nil, nil},
	{52, 53, nil, []string{"idx_events_project_moves"}, nil, nil, nil},
	{53, 54, nil, nil, nil, nil, nil},
	{54, 55, nil, nil, nil, nil, nil},
	{55, 56, nil, nil, nil, nil, nil},
	{56, 57, nil, nil, nil, []string{`ALTER TABLE pending_claim_requests ADD COLUMN accepted_upstream INTEGER NOT NULL DEFAULT 0`, `UPDATE pending_claim_requests SET accepted_upstream = 1 WHERE last_attempt_at IS NOT NULL AND rejected_at IS NULL AND resolved_at IS NULL`}, nil},
	{57, 58, nil, nil, nil, []string{`UPDATE pending_claim_requests SET rejected_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), last_attempt_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), last_error = 'set aside at upgrade' WHERE rejected_at IS NULL AND resolved_at IS NULL`}, nil},
	{58, 59, nil, []string{"idx_cron_runs_project_skipped"}, nil, nil, []string{"cron_runs"}},
	{59, 60, nil, []string{"idx_events_cron_summary_v2", "idx_cron_runs_summary_v2"}, nil, nil, nil},
	{60, 61, []string{"cron_access_policies", "cron_access_teams"}, []string{"idx_cron_access_teams_team"}, nil, nil, nil},
	{61, 62, nil, []string{"idx_events_close_idempotency"}, nil, nil, nil},
	{62, 63, nil, []string{"idx_events_claim_violated"}, nil, nil, nil},
	{63, 64, nil, nil, nil, []string{`ALTER TABLE api_tokens ADD COLUMN access TEXT NOT NULL DEFAULT 'write'`}, nil},
	{64, 65, nil, []string{"idx_issue_claims_issue", "idx_pending_claim_requests_issue"}, nil, nil, nil},
	{65, 66, nil, nil, nil, []string{"ALTER TABLE import_mappings ADD COLUMN source_snapshot TEXT", `UPDATE import_mappings AS m
SET source_snapshot = json_object('assignee', i.owner)
FROM issues AS i
WHERE m.issue_id = i.id AND m.object_type = 'issue' AND m.source LIKE 'github:%'
  AND i.owner IS NOT NULL AND i.assignment_expires_on IS NULL
  AND (SELECT e.type IN ('issue.created', 'issue.updated') AND json_extract(e.payload, '$.source') = m.source
       FROM events AS e
       WHERE e.issue_id = i.id AND (
         e.type IN ('issue.created', 'issue.assigned', 'issue.assignment_renewed', 'issue.unassigned')
         OR (e.type = 'issue.updated' AND json_type(e.payload, '$.owner') IS NOT NULL))
       ORDER BY e.id DESC LIMIT 1)`}, nil},
	{66, 67, nil, nil, nil, []string{`UPDATE import_mappings AS m
SET source_snapshot = json_object('assignee', i.owner)
FROM issues AS i
WHERE m.issue_id = i.id AND m.object_type = 'issue' AND m.source_snapshot IS NULL AND m.source NOT LIKE 'github:%'
  AND i.owner IS NOT NULL AND i.assignment_expires_on IS NULL
  AND (SELECT e.type IN ('issue.created', 'issue.updated') AND json_extract(e.payload, '$.source') = m.source
       FROM events AS e
       WHERE e.issue_id = i.id AND (
         e.type IN ('issue.created', 'issue.assigned', 'issue.assignment_renewed', 'issue.unassigned')
         OR (e.type = 'issue.updated' AND json_type(e.payload, '$.owner') IS NOT NULL))
       ORDER BY e.id DESC LIMIT 1)`}, nil},
	{67, 68, nil, nil, nil, nil, nil},
	{From: 68, To: 69,
		TablesAndTriggers: []string{"close_messages_fts", "events_ai_close_fts", "events_ad_close_fts"},
		Statements: []string{`INSERT INTO close_messages_fts(rowid, message)
 SELECT id, json_extract(payload, '$.message') FROM events
 WHERE type = 'issue.closed' AND json_type(payload, '$.message') = 'text'
   AND json_extract(payload, '$.message') <> ''`},
	},
	{69, 70, nil, []string{"idx_events_link_history"}, nil, nil, nil},
	{70, 71, nil, nil, nil, nil, nil},
	{71, 72, nil, nil, nil, nil, nil},
	{72, 73, nil, []string{"idx_events_next_claim"}, nil, nil, nil},
	{73, 74, nil, nil, nil, nil, nil},
	{74, 75, nil, []string{"uniq_federation_quarantine_active"}, nil, []string{`DROP INDEX uniq_federation_quarantine_active`}, nil},
	{75, 76, nil, []string{"idx_events_issue_status"}, nil, nil, nil},
	{76, 77, nil, nil, nil, nil, nil},
	{
		From:              77,
		To:                78,
		TablesAndTriggers: []string{"event_link_refs", "events_ai_link_refs", "events_au_link_refs", "events_ad_link_refs"},
		Indexes:           []string{"idx_event_link_refs_event", "idx_events_project_events"},
		Statements: []string{
			`WITH link_rows(id, type, issue_uid, payload) AS MATERIALIZED (
  SELECT id, type, issue_uid, payload
  FROM events
  WHERE type IN ('issue.linked','issue.unlinked','issue.links_changed')
     OR (type IN ('issue.created','issue.snapshot')
         AND json_type(payload, '$.links') = 'array'
         AND json_array_length(payload, '$.links') > 0)
     OR (type = 'issue.moved'
         AND json_type(payload, '$.snapshot') = 'object'
         AND json_type(payload, '$.snapshot.links') = 'array'
         AND json_array_length(payload, '$.snapshot.links') > 0)
)
INSERT OR IGNORE INTO event_link_refs(issue_uid, event_id)
SELECT uid, id FROM (
  SELECT id, issue_uid AS uid FROM link_rows
  UNION ALL SELECT id, CASE WHEN json_type(payload, '$.from_uid') = 'text' THEN json_extract(payload, '$.from_uid') END FROM link_rows WHERE type IN ('issue.linked','issue.unlinked')
  UNION ALL SELECT id, CASE WHEN json_type(payload, '$.to_uid') = 'text' THEN json_extract(payload, '$.to_uid') END FROM link_rows WHERE type IN ('issue.linked','issue.unlinked')
  UNION ALL SELECT id, CASE WHEN json_type(payload, '$.link_from_uid') = 'text' THEN json_extract(payload, '$.link_from_uid') END FROM link_rows WHERE type IN ('issue.linked','issue.unlinked')
  UNION ALL SELECT id, CASE WHEN json_type(payload, '$.link_to_uid') = 'text' THEN json_extract(payload, '$.link_to_uid') END FROM link_rows WHERE type IN ('issue.linked','issue.unlinked')
  UNION ALL SELECT id, CASE WHEN json_type(payload, '$.parent_set_uid') = 'text' THEN json_extract(payload, '$.parent_set_uid') END FROM link_rows WHERE type = 'issue.links_changed'
  UNION ALL SELECT id, CASE WHEN json_type(payload, '$.parent_removed_uid') = 'text' THEN json_extract(payload, '$.parent_removed_uid') END FROM link_rows WHERE type = 'issue.links_changed'
  UNION ALL SELECT r.id, j.value FROM link_rows r, json_each(CASE WHEN json_type(r.payload, '$.blocks_added_uids') = 'array' THEN json_extract(r.payload, '$.blocks_added_uids') ELSE '[]' END) AS j WHERE r.type = 'issue.links_changed' AND j.type = 'text'
  UNION ALL SELECT r.id, j.value FROM link_rows r, json_each(CASE WHEN json_type(r.payload, '$.blocks_removed_uids') = 'array' THEN json_extract(r.payload, '$.blocks_removed_uids') ELSE '[]' END) AS j WHERE r.type = 'issue.links_changed' AND j.type = 'text'
  UNION ALL SELECT r.id, j.value FROM link_rows r, json_each(CASE WHEN json_type(r.payload, '$.blocked_by_added_uids') = 'array' THEN json_extract(r.payload, '$.blocked_by_added_uids') ELSE '[]' END) AS j WHERE r.type = 'issue.links_changed' AND j.type = 'text'
  UNION ALL SELECT r.id, j.value FROM link_rows r, json_each(CASE WHEN json_type(r.payload, '$.blocked_by_removed_uids') = 'array' THEN json_extract(r.payload, '$.blocked_by_removed_uids') ELSE '[]' END) AS j WHERE r.type = 'issue.links_changed' AND j.type = 'text'
  UNION ALL SELECT r.id, j.value FROM link_rows r, json_each(CASE WHEN json_type(r.payload, '$.related_added_uids') = 'array' THEN json_extract(r.payload, '$.related_added_uids') ELSE '[]' END) AS j WHERE r.type = 'issue.links_changed' AND j.type = 'text'
  UNION ALL SELECT r.id, j.value FROM link_rows r, json_each(CASE WHEN json_type(r.payload, '$.related_removed_uids') = 'array' THEN json_extract(r.payload, '$.related_removed_uids') ELSE '[]' END) AS j WHERE r.type = 'issue.links_changed' AND j.type = 'text'
  UNION ALL SELECT r.id, json_extract(j.value, '$.to_issue_uid') FROM link_rows r, json_each(r.payload, '$.links') AS j WHERE r.type IN ('issue.created','issue.snapshot') AND j.type = 'object' AND json_type(j.value, '$.to_issue_uid') = 'text'
  UNION ALL SELECT r.id, json_extract(j.value, '$.to_issue_uid') FROM link_rows r, json_each(r.payload, '$.snapshot.links') AS j WHERE r.type = 'issue.moved' AND j.type = 'object' AND json_type(j.value, '$.to_issue_uid') = 'text'
) WHERE typeof(uid) = 'text' AND uid <> ''`,
		},
	},
	{78, 79, []string{"federation_reset_import_mappings"}, []string{"idx_federation_reset_import_mappings_owner"}, nil, []string{`ALTER TABLE federation_bindings ADD COLUMN replay_generation INTEGER NOT NULL DEFAULT 0`}, nil},
	{79, 80, nil, []string{"idx_events_project_created", "idx_events_project_type_id"}, nil, nil, nil},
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

// UpgradeInPlace applies the registered changes and stamps their version atomically.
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
		tablesAndTriggers, indexes, err := canonicalSQL(ctx)
		if err != nil {
			return err
		}
		retired := retiredIndexes(version)
		skipped := map[string]bool{}
		for _, step := range inPlaceUpgrades {
			if step.From < version {
				continue
			}
			for _, name := range step.DropIndexes {
				if skipped[name] {
					continue
				}
				if _, err := tx.ExecContext(ctx, `DROP INDEX `+name); err != nil {
					return fmt.Errorf("drop index %s: %w", name, err)
				}
			}
			for _, name := range step.RebuildTables {
				if err := rebuildTable(ctx, tx, name, tablesAndTriggers, indexes); err != nil {
					return err
				}
			}
			for _, name := range step.TablesAndTriggers {
				ddl, ok := tablesAndTriggers[name]
				if !ok {
					return fmt.Errorf("canonical table or trigger %s is missing", name)
				}
				if _, err := tx.ExecContext(ctx, ddl); err != nil {
					return fmt.Errorf("add table or trigger %s: %w", name, err)
				}
			}
			for _, statement := range step.Statements {
				if _, err := tx.ExecContext(ctx, statement); err != nil {
					return fmt.Errorf("upgrade schema %d to %d: %w", step.From, step.To, err)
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
			if rebuild := inPlaceRebuilds[step.From]; rebuild != nil {
				if err := rebuild(ctx, tx, tablesAndTriggers, indexes); err != nil {
					return err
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
// It refuses a table that another table's foreign key, a trigger or a view
// references, because renaming the table aside would rewrite or break those
// references, and a table whose columns differ from the canonical ones, because
// the copy is by column name.
func rebuildTable(ctx context.Context, tx *sql.Tx, name string, tables, indexes map[string]string) error {
	ddl, ok := tables[name]
	if !ok {
		return fmt.Errorf("canonical table %s is missing", name)
	}
	if err := refuseReferencedTable(ctx, tx, name); err != nil {
		return err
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
	columns, err := sameColumns(ctx, tx, name, old)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+name+`(`+columns+`) SELECT `+columns+` FROM `+old); err != nil { //nolint:gosec // name comes from the fixed inPlaceUpgrades list and columns from the canonical table; no value enters SQL.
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

// refuseReferencedTable errors when a foreign key of another table, a trigger
// or a view refers to name. Matching trigger and view text by name is
// deliberately conservative.
func refuseReferencedTable(ctx context.Context, tx *sql.Tx, name string) error {
	var referrer string
	err := tx.QueryRowContext(ctx, `SELECT m.name FROM sqlite_master m, pragma_foreign_key_list(m.name) f
WHERE m.type='table' AND m.name<>?1 AND lower(f."table")=lower(?1) LIMIT 1`, name).Scan(&referrer)
	if err == nil {
		return fmt.Errorf("cannot rebuild table %s: table %s has a foreign key to it", name, referrer)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check foreign keys to %s: %w", name, err)
	}
	var kind string
	err = tx.QueryRowContext(ctx, `SELECT type||' '||name FROM sqlite_master
WHERE type IN ('trigger','view') AND (lower(tbl_name)=lower(?1) OR instr(lower(sql), lower(?1))>0) LIMIT 1`, name).Scan(&kind)
	if err == nil {
		return fmt.Errorf("cannot rebuild table %s: %s references it", name, kind)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check triggers and views on %s: %w", name, err)
	}
	return nil
}

// tableColumns lists a table's columns in order.
func tableColumns(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		return nil, fmt.Errorf("list columns of %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	var columns []string
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return nil, fmt.Errorf("read column of %s: %w", table, err)
		}
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list columns of %s: %w", table, err)
	}
	return columns, nil
}

// sameColumns returns the canonical table's quoted column list after checking
// that the old table has exactly those columns.
func sameColumns(ctx context.Context, tx *sql.Tx, name, old string) (string, error) {
	want, err := tableColumns(ctx, tx, name)
	if err != nil {
		return "", err
	}
	have, err := tableColumns(ctx, tx, old)
	if err != nil {
		return "", err
	}
	if !slices.Equal(slices.Sorted(slices.Values(want)), slices.Sorted(slices.Values(have))) {
		return "", fmt.Errorf("cannot rebuild table %s: its columns %v differ from the canonical columns %v", name, have, want)
	}
	quoted := make([]string, len(want))
	for i, column := range want {
		quoted[i] = `"` + column + `"`
	}
	return strings.Join(quoted, ","), nil
}

// canonicalSQL reads the canonical schema's table, trigger and index DDL by name.
func canonicalSQL(ctx context.Context) (tablesAndTriggers, indexes map[string]string, err error) {
	canonical, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, nil, fmt.Errorf("open canonical schema: %w", err)
	}
	defer func() { _ = canonical.Close() }()
	canonical.SetMaxOpenConns(1)
	if _, err := canonical.ExecContext(ctx, schemaSQL); err != nil {
		return nil, nil, fmt.Errorf("create canonical schema: %w", err)
	}
	rows, err := canonical.QueryContext(ctx, `SELECT type,name,sql FROM sqlite_master WHERE type IN ('table','trigger','index') AND sql IS NOT NULL`)
	if err != nil {
		return nil, nil, fmt.Errorf("read canonical schema: %w", err)
	}
	defer func() { _ = rows.Close() }()
	tablesAndTriggers, indexes = map[string]string{}, map[string]string{}
	for rows.Next() {
		var kind, name, statement string
		if err := rows.Scan(&kind, &name, &statement); err != nil {
			return nil, nil, fmt.Errorf("read canonical schema entry: %w", err)
		}
		if kind != "index" {
			tablesAndTriggers[name] = statement
		} else {
			indexes[name] = statement
		}
	}
	return tablesAndTriggers, indexes, rows.Err()
}
