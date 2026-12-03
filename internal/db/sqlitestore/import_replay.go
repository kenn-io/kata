package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/db"
	katauid "go.kenn.io/kata/internal/uid"
)

// ImportReplay performs the entire JSONL import as one atomic transaction.
// recs must already be normalized to the current shape (jsonl does cutover +
// version fills before calling). The flow:
//  1. validate every record up front so a malformed batch never mutates the DB.
//  2. open a tx, defer FK enforcement so out-of-order child rows don't fail.
//  3. delete the auto-created system project so the imported one (if present)
//     wins, then dispatch every record in slice order.
//  4. ensure the system project exists, replay the api_tokens projection from
//     the imported events, stamp the current schema_version, reconcile
//     sqlite_sequence, validate FKs + integrity, commit.
//  5. refresh the cached instance UID — default mode overwrites it with the
//     source's.
func (d *Store) ImportReplay(ctx context.Context, recs []db.ImportRecord, opts db.ImportOptions) error {
	err := d.RetryTransient(ctx, func() error {
		return d.importReplay(ctx, recs, opts)
	})
	if err != nil {
		return err
	}
	d.invalidateRelayHistoryValidationCache()
	if err := d.RefreshInstanceUID(ctx); err != nil {
		return err
	}
	return nil
}

func (d *Store) importReplay(ctx context.Context, recs []db.ImportRecord, opts db.ImportOptions) error {
	if err := db.ValidateImportReplay(recs, opts); err != nil {
		return err
	}
	if !opts.MergeProject {
		recs = db.ReconcileOwnerCronWorkflowReplay(recs)
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin import: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys=ON`); err != nil {
		return fmt.Errorf("defer foreign keys: %w", err)
	}
	if opts.MergeProject {
		offsets, err := projectMergeOffsets(ctx, tx)
		if err != nil {
			return err
		}
		recs, err = db.PrepareProjectMergeRecords(recs, offsets,
			func(uid string) (int64, bool, error) {
				var id int64
				err := tx.QueryRowContext(ctx, `SELECT id FROM issues WHERE uid = ?`, uid).Scan(&id)
				if errors.Is(err, sql.ErrNoRows) {
					return 0, false, nil
				}
				return id, err == nil, err
			})
		if err != nil {
			return err
		}
		if err := refuseProjectMergeUIDCollisions(ctx, tx, recs); err != nil {
			return err
		}
	} else {
		// Reserve SQLite's writer before reading ownership. This also waits for
		// an already-started writer, then observes its committed evidence. The
		// zero-row update changes no data and retains the reservation to commit.
		if _, err := tx.ExecContext(ctx, `UPDATE meta SET value=value WHERE 0`); err != nil {
			return fmt.Errorf("reserve restore writer: %w", err)
		}
		if err := clearReplayTarget(ctx, tx, opts.RequireFreshTarget, d.instanceUID); err != nil {
			return err
		}
	}
	var targetIdentity replayInstanceIdentity
	if !opts.MergeProject {
		if targetIdentity, err = readReplayInstanceIdentity(ctx, tx); err != nil {
			return err
		}
		// Installing an already-prepared replacement has file-replacement
		// semantics for metadata as well as rows. Ordinary replay keeps its
		// existing target-metadata policy. Ownership was checked before either.
		if d.replaceTargetMetadata {
			if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key NOT IN ('instance_uid','instance_created_at')`); err != nil {
				return fmt.Errorf("clear replacement metadata: %w", err)
			}
		}
		// Labels describe the restored enrollment inventory, so target-only
		// labels must not survive a replacement restore.
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,?)=?`, len(db.FederationSpokeNamePrefix), db.FederationSpokeNamePrefix); err != nil {
			return fmt.Errorf("clear target spoke names: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE substr(key,1,?)=?`, len(db.FormerInstanceUIDMetaPrefix), db.FormerInstanceUIDMetaPrefix); err != nil {
			return fmt.Errorf("clear target former instance UIDs: %w", err)
		}
		// The key check travels with the subscription rows. A full restore
		// replaces both, so the target's value must not outlive its rows. The
		// scan position never travels: without it the restored daemon pings
		// every subscriber once, since a restore can roll an inbox back.
		for _, key := range []string{db.MetaKeyMCPEventsKeyCheck, db.MetaKeyMCPEventsScanPosition, db.MetaKeyMCPEventsRematch} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=?`, key); err != nil {
				return fmt.Errorf("clear import target %s: %w", key, err)
			}
		}
		// meta survives the clear; drop the target's creation time so a source
		// UID never inherits it.
		if _, err := tx.ExecContext(ctx, `DELETE FROM meta WHERE key=?`, db.MetaKeyInstanceCreatedAt); err != nil {
			return fmt.Errorf("clear import target %s: %w", db.MetaKeyInstanceCreatedAt, err)
		}
	}

	var skippedMissingPeer, skippedDup, skippedMappings, skippedUndeliverable, skippedCycles, skippedSecondParents int
	skippedLinkIDs := make(map[int64]struct{})
	for _, r := range db.OrderImportRecords(recs) {
		skip, err := importRecord(ctx, tx, r, opts, skippedLinkIDs)
		if err != nil {
			return err
		}
		switch skip {
		case linkSkipMissingPeer:
			skippedMissingPeer++
			if link, ok := r.(*db.LinkExport); ok {
				skippedLinkIDs[link.ID] = struct{}{}
			}
		case linkSkipUndeliverable, linkSkipParentCycle, linkSkipSecondParent:
			switch skip {
			case linkSkipUndeliverable:
				skippedUndeliverable++
			case linkSkipParentCycle:
				skippedCycles++
			default:
				skippedSecondParents++
			}
			if link, ok := r.(*db.LinkExport); ok {
				skippedLinkIDs[link.ID] = struct{}{}
			}
		case linkSkipDuplicate:
			skippedDup++
		case linkSkipMapping:
			skippedMappings++
		}
	}
	if skippedUndeliverable > 0 {
		fmt.Fprintf(os.Stderr,
			"note: skipped %d link record(s) between projects that a relay between hubs cannot deliver\n",
			skippedUndeliverable)
	}
	if skippedCycles > 0 {
		fmt.Fprintf(os.Stderr,
			"note: skipped %d parent link record(s) that would close a cycle with links already in the target\n",
			skippedCycles)
	}
	if skippedSecondParents > 0 {
		fmt.Fprintf(os.Stderr,
			"note: skipped %d parent link record(s) for task(s) that already have a parent in the target\n",
			skippedSecondParents)
	}
	if skippedMissingPeer > 0 {
		fmt.Fprintf(os.Stderr,
			"note: skipped %d link record(s) whose peer issue is not in this envelope or database\n",
			skippedMissingPeer)
	}
	if skippedDup > 0 {
		fmt.Fprintf(os.Stderr,
			"note: skipped %d duplicate link record(s) (edge already present)\n",
			skippedDup)
	}
	if skippedMappings > 0 {
		fmt.Fprintf(os.Stderr,
			"note: skipped %d import mapping record(s) referencing skipped link(s)\n",
			skippedMappings)
	}
	if err := d.replayCommentDisplayEvents(ctx, tx, recs); err != nil {
		return err
	}
	if err := ensureSystemProject(ctx, tx); err != nil {
		return err
	}
	if !opts.MergeProject {
		if !d.replaceTargetMetadata {
			if err := restoreReplayInstanceCreatedAt(ctx, tx, targetIdentity); err != nil {
				return err
			}
		}
		if err := replayAPITokenProjection(ctx, tx); err != nil {
			return err
		}
		if err := recordImportSchemaVersion(ctx, tx); err != nil {
			return err
		}
	}
	if err := reconcileSequences(ctx, tx); err != nil {
		return err
	}
	if err := validateBeforeCommit(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit import: %w", err)
	}
	return nil
}

func (d *Store) replayCommentDisplayEvents(ctx context.Context, tx *sql.Tx, records []db.ImportRecord) error {
	var instanceUID string
	displayByIssue := make(map[int64]map[string]string)
	creationHistoryByIssue := make(map[int64]map[string]struct{})
	for _, record := range records {
		comment, ok := record.(*db.CommentExport)
		if !ok || comment.AttributedTeammate == nil {
			continue
		}
		var issueID, projectID int64
		var issueUID, projectUID, projectName string
		commentArgs := []any{}
		commentPredicate := db.CommentUIDLookupPredicate("c.uid", comment.UID, &commentArgs, func(int) string { return "?" }, db.CommentDisplaySQLite)
		err := tx.QueryRowContext(ctx, `SELECT i.id, i.uid, i.project_id, p.uid, p.name
 FROM comments c JOIN issues i ON i.id=c.issue_id JOIN projects p ON p.id=i.project_id
 WHERE `+commentPredicate, commentArgs...).Scan(&issueID, &issueUID, &projectID, &projectUID, &projectName)
		if err != nil {
			return fmt.Errorf("restore comment display %q: find owning issue: %w", comment.UID, err)
		}
		display, loaded := displayByIssue[issueID]
		if !loaded {
			var creationHistory map[string]struct{}
			display, creationHistory, err = db.CommentDisplayContributionsWithHistoryTx(
				ctx, tx, issueID, func(int) string { return "?" }, db.CommentDisplaySQLite,
			)
			if err != nil {
				return fmt.Errorf("restore comment display %q: read retained history: %w", comment.UID, err)
			}
			displayByIssue[issueID] = display
			creationHistoryByIssue[issueID] = creationHistory
		}
		commentUID := db.CommentLookupKey(comment.UID)
		if retained, found := display[commentUID]; found && retained == *comment.AttributedTeammate {
			if _, hasCreationHistory := creationHistoryByIssue[issueID][commentUID]; hasCreationHistory {
				continue
			}
		}
		if db.CommentDisplayContribution(nil, comment.Teammate) == *comment.AttributedTeammate {
			continue
		}
		if instanceUID == "" {
			if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, "instance_uid").Scan(&instanceUID); err != nil {
				return fmt.Errorf("restore comment display: read instance uid: %w", err)
			}
		}
		payload, err := db.CommentDisplayEventPayload(*comment)
		if err != nil {
			return fmt.Errorf("restore comment display %q: encode event: %w", comment.UID, err)
		}
		if _, err := d.insertEventTx(ctx, tx, eventInsert{
			ProjectID: projectID, ProjectUID: projectUID, ProjectName: projectName,
			IssueID: &issueID, IssueUID: &issueUID,
			Type: "issue.commented", Actor: comment.Author, Payload: string(payload),
			OriginInstanceUID: instanceUID, CreatedAt: comment.CreatedAt, SkipRelay: true,
		}); err != nil {
			return fmt.Errorf("restore comment display %q: insert event: %w", comment.UID, err)
		}
		display[commentUID] = *comment.AttributedTeammate
		creationHistoryByIssue[issueID][commentUID] = struct{}{}
	}
	return nil
}

func projectMergeOffsets(ctx context.Context, tx *sql.Tx) (db.ProjectMergeOffsets, error) {
	var offsets db.ProjectMergeOffsets
	err := tx.QueryRowContext(ctx, `
		SELECT
		 MAX((SELECT COALESCE(MAX(id), 0) FROM projects), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='projects'), 0)) + 1,
		 MAX((SELECT COALESCE(MAX(id), 0) FROM project_aliases), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='project_aliases'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM issue_sync_bindings), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='issue_sync_bindings'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM recurrences), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='recurrences'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM issues), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='issues'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM comments), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='comments'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM links), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='links'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM import_mappings), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='import_mappings'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM federation_quarantine), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='federation_quarantine'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM federation_enrollments), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='federation_enrollments'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM issue_claims), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='issue_claims'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM pending_claim_requests), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='pending_claim_requests'), 0)),
		 MAX(
			(SELECT COALESCE(MAX(id), 0) FROM events),
			COALESCE((SELECT seq FROM sqlite_sequence WHERE name='events'), 0),
			(SELECT COALESCE(MAX(purge_reset_after_event_id), 0) FROM purge_log),
			(SELECT COALESCE(MAX(purge_reset_after_event_id), 0) FROM project_purge_log)
		 ),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM purge_log), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='purge_log'), 0)),
		 MAX((SELECT COALESCE(MAX(id), 0) FROM project_purge_log), COALESCE((SELECT seq FROM sqlite_sequence WHERE name='project_purge_log'), 0))
	`).Scan(
		&offsets.TargetProjectID, &offsets.Alias, &offsets.SyncBinding,
		&offsets.Recurrence, &offsets.Issue, &offsets.Comment, &offsets.Link,
		&offsets.ImportMapping, &offsets.Quarantine, &offsets.Enrollment,
		&offsets.Claim, &offsets.PendingClaim, &offsets.Event,
		&offsets.PurgeLog, &offsets.ProjectPurgeLog,
	)
	if err != nil {
		return db.ProjectMergeOffsets{}, fmt.Errorf("inspect project merge ID ranges: %w", err)
	}
	for _, entry := range []struct {
		table string
		value *int64
	}{
		{"cron_jobs", &offsets.CronJob}, {"cron_workflows", &offsets.CronWorkflow}, {"cron_runs", &offsets.CronRun},
	} {
		if err := tx.QueryRowContext(ctx, "SELECT MAX((SELECT COALESCE(MAX(id),0) FROM "+entry.table+"),COALESCE((SELECT seq FROM sqlite_sequence WHERE name=$1),0))", entry.table).Scan(entry.value); err != nil {
			return offsets, err
		}
	}
	return offsets, nil
}

func refuseProjectMergeUIDCollisions(ctx context.Context, tx *sql.Tx, recs []db.ImportRecord) error {
	type uidCheck struct{ table, column, kind, uid string }
	checks := make([]uidCheck, 0, len(recs))
	for _, rec := range recs {
		switch rec := rec.(type) {
		case *db.ProjectExport:
			checks = append(checks, uidCheck{"projects", "uid", "project", rec.UID})
		case *db.IssueExport:
			checks = append(checks, uidCheck{"issues", "uid", "issue", rec.UID})
		case *db.CommentExport:
			checks = append(checks, uidCheck{"comments", "uid", "comment", rec.UID})
		case *db.CronJobExport:
			checks = append(checks, uidCheck{"cron_jobs", "uid", "cron job", rec.UID})
		case *db.CronWorkflowExport:
			checks = append(checks, uidCheck{"cron_workflows", "uid", "cron workflow", rec.UID})
		case *db.CronRunExport:
			checks = append(checks, uidCheck{"cron_runs", "uid", "cron run", rec.UID})
		case *db.RecurrenceExport:
			checks = append(checks, uidCheck{"recurrences", "uid", "recurrence", rec.UID})
		case *db.IssueClaimExport:
			checks = append(checks, uidCheck{"issue_claims", "claim_uid", "claim", rec.ClaimUID})
		case *db.PendingClaimRequestExport:
			checks = append(checks, uidCheck{"pending_claim_requests", "request_uid", "pending claim", rec.RequestUID})
		case *db.EventExport:
			checks = append(checks, uidCheck{"events", "uid", "event", rec.UID})
		case *db.PurgeLogExport:
			checks = append(checks, uidCheck{"purge_log", "uid", "purge log", rec.UID})
		case *db.ExternalRootBindingExport:
			checks = append(checks, uidCheck{
				"external_root_bindings", "uid", "external root binding", rec.UID,
			})
		}
	}
	for _, check := range checks {
		if check.uid == "" {
			continue
		}
		if check.kind == "comment" {
			identity := db.CanonicalCommentUID(check.uid)
			if katauid.Valid(identity) {
				handle := strings.ToLower(identity[len(identity)-6:])
				rows, err := tx.QueryContext(ctx,
					`SELECT uid FROM comments WHERE lower(substr(uid,21)) = ?`, handle)
				if err != nil {
					return fmt.Errorf("check project merge comment UID: %w", err)
				}
				var collision string
				for rows.Next() {
					var existing string
					if err := rows.Scan(&existing); err != nil {
						_ = rows.Close()
						return fmt.Errorf("check project merge comment UID: %w", err)
					}
					existingIdentity := db.CanonicalCommentUID(existing)
					if katauid.Valid(existingIdentity) && existingIdentity == identity {
						collision = existing
						break
					}
				}
				rowsErr := rows.Err()
				closeErr := rows.Close()
				if rowsErr != nil {
					return fmt.Errorf("check project merge comment UID: %w", rowsErr)
				}
				if closeErr != nil {
					return fmt.Errorf("check project merge comment UID: %w", closeErr)
				}
				if collision != "" {
					return fmt.Errorf("project merge refused: %s UID %q already exists", check.kind, check.uid)
				}
				continue
			}
		}
		var exists bool
		query := `SELECT EXISTS (SELECT 1 FROM ` + check.table + ` WHERE ` + check.column + ` = ?)`
		if err := tx.QueryRowContext(ctx, query, check.uid).Scan(&exists); err != nil { //nolint:gosec // identifiers are fixed above
			return fmt.Errorf("check project merge %s UID: %w", check.kind, err)
		}
		if exists {
			return fmt.Errorf("project merge refused: %s UID %q already exists", check.kind, check.uid)
		}
	}
	return nil
}

// clearReplayTarget makes ImportReplay a whole-database replacement rather
// than a merge. meta remains in place so NewInstance can retain the target's
// instance UID; imported meta rows overwrite it in the default restore mode.
func clearReplayTarget(
	ctx context.Context,
	tx *sql.Tx,
	requireFresh bool,
	expectedInstanceUID string,
) error {
	if requireFresh {
		// Acquire SQLite's write lock before inspecting the precondition so no
		// writer can appear between validation and replacement.
		if _, err := tx.ExecContext(ctx,
			`UPDATE meta SET value=value WHERE key='schema_version'`); err != nil {
			return fmt.Errorf("lock fresh import target: %w", err)
		}
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT name
		FROM pragma_table_list
		WHERE schema='main' AND type='table'
		  AND name <> 'meta' AND name NOT LIKE 'sqlite_%'
		ORDER BY name`)
	if err != nil {
		return fmt.Errorf("inspect import target tables: %w", err)
	}
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan import target table: %w", err)
		}
		tables = append(tables, table)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("inspect import target tables: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close import target table inventory: %w", err)
	}
	if requireFresh {
		if err := validateFreshReplayTarget(ctx, tx, tables, expectedInstanceUID); err != nil {
			return err
		}
	}
	// Virtual and shadow FTS tables are excluded by pragma_table_list's type;
	// deleting issues/comments maintains them through the schema triggers.
	for _, table := range []string{"cron_runs", "cron_jobs", "cron_workflows"} {
		//nolint:gosec // Table comes from the fixed cron table list.
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return err
		}
	}
	for _, table := range tables {
		quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+quoted); err != nil { //nolint:gosec // catalog identifier is quoted above
			return fmt.Errorf("clear import target table %s: %w", table, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_sequence`); err != nil {
		return fmt.Errorf("clear import target sequences: %w", err)
	}
	return nil
}

// replayInstanceIdentity is the target's instance UID and creation time
// before replay; createdAt is empty when the UID predates recording it.
type replayInstanceIdentity struct {
	uid       string
	createdAt string
}

func readReplayInstanceIdentity(ctx context.Context, tx *sql.Tx) (replayInstanceIdentity, error) {
	var identity replayInstanceIdentity
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(CASE WHEN key='instance_uid' THEN value END), ''),
		       COALESCE(MAX(CASE WHEN key=? THEN value END), '')
		FROM meta`, db.MetaKeyInstanceCreatedAt).Scan(&identity.uid, &identity.createdAt)
	if err != nil {
		return identity, fmt.Errorf("read import target instance identity: %w", err)
	}
	return identity, nil
}

// restoreReplayInstanceCreatedAt keeps the creation time paired with the
// instance UID replay ends with: the target's own when its UID survived, or
// only what the source supplied when the source's UID replaced it.
func restoreReplayInstanceCreatedAt(ctx context.Context, tx *sql.Tx, target replayInstanceIdentity) error {
	var finalUID string
	if err := tx.QueryRowContext(ctx,
		`SELECT value FROM meta WHERE key='instance_uid'`).Scan(&finalUID); err != nil {
		return fmt.Errorf("read restored instance_uid: %w", err)
	}
	var err error
	switch {
	case finalUID != target.uid:
		return nil
	case target.createdAt == "":
		_, err = tx.ExecContext(ctx, `DELETE FROM meta WHERE key=?`, db.MetaKeyInstanceCreatedAt)
	default:
		_, err = tx.ExecContext(ctx,
			`INSERT INTO meta(key, value) VALUES(?, ?)
			 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			db.MetaKeyInstanceCreatedAt, target.createdAt)
	}
	if err != nil {
		return fmt.Errorf("restore %s: %w", db.MetaKeyInstanceCreatedAt, err)
	}
	return nil
}

func validateFreshReplayTarget(
	ctx context.Context,
	tx *sql.Tx,
	tables []string,
	expectedInstanceUID string,
) error {
	var instanceUID, schemaVersion, policyRevision string
	var metaRows, unknownKeys int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(MAX(CASE WHEN key='instance_uid' THEN value END), ''),
		       COALESCE(MAX(CASE WHEN key='schema_version' THEN value END), ''),
 COALESCE(MAX(CASE WHEN key='project_access_revision' THEN value END), ''),
 COALESCE(SUM(CASE WHEN key NOT IN ('instance_uid','schema_version','created_by_version','project_access_revision') THEN 1 ELSE 0 END),0)
		FROM meta WHERE key<>?`, db.MetaKeyInstanceCreatedAt).Scan(&metaRows, &instanceUID, &schemaVersion, &policyRevision, &unknownKeys); err != nil {
		return fmt.Errorf("inspect fresh import metadata: %w", err)
	}
	if metaRows != 4 || unknownKeys != 0 || policyRevision != "1" || instanceUID != expectedInstanceUID ||
		schemaVersion != strconv.Itoa(db.CurrentSchemaVersion()) {
		return fmt.Errorf("import requires a fresh target: metadata changed")
	}
	var projects, systemProjects int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(CASE WHEN uid=? AND name=? THEN 1 ELSE 0 END), 0)
		FROM projects`, db.SystemProjectUID, db.SystemProjectName).
		Scan(&projects, &systemProjects); err != nil {
		return fmt.Errorf("inspect fresh import projects: %w", err)
	}
	if projects != 1 || systemProjects != 1 {
		return fmt.Errorf("import requires a fresh target: project state exists")
	}
	for _, table := range tables {
		if table == "projects" {
			continue
		}
		quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
		var populated bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM `+quoted+` LIMIT 1)`).Scan(&populated); err != nil { //nolint:gosec // catalog identifier is quoted above
			return fmt.Errorf("inspect fresh import table %s: %w", table, err)
		}
		if populated {
			return fmt.Errorf("import requires a fresh target: table %s contains state", table)
		}
	}
	return nil
}

// linkSkip classifies why importLink or importMapping skipped a record.
type linkSkip int

const (
	linkSkipNone          linkSkip = iota // not skipped; record was inserted
	linkSkipMissingPeer                   // peer issue absent from envelope/database
	linkSkipDuplicate                     // edge already present (natural-key no-op)
	linkSkipMapping                       // import_mapping references a skipped link
	linkSkipUndeliverable                 // merge link between projects that a relay cannot deliver
	linkSkipParentCycle                   // merge parent link that would close a cycle in the target
	linkSkipSecondParent                  // merge parent link for a task that already has a parent in the target
)

// importRecord applies one record. For link records importLink may signal a
// skip; for import_mapping records importMapping consults skippedLinkIDs to
// skip mappings whose link was already skipped. Every other kind returns
// linkSkipNone. The replay loop counts each reason separately and emits
// per-reason aggregate notes.
func importRecord(ctx context.Context, tx *sql.Tx, r db.ImportRecord, opts db.ImportOptions, skippedLinkIDs map[int64]struct{}) (linkSkip, error) {
	switch rec := r.(type) {
	case *db.CronJobExport, *db.CronWorkflowExport, *db.CronRunExport:
		return linkSkipNone, db.ReplayCronRecord(ctx, tx, rec, false)
	case *db.MCPEventSubscriptionExport:
		if opts.MergeProject {
			return linkSkipNone, fmt.Errorf("%s records cannot be merged into a project", db.ImportKindMCPEventSubscription)
		}
		return linkSkipNone, wrapImportErr(db.ImportKindMCPEventSubscription, db.ReplayMCPEventSubscription(ctx, tx, rec))
	case *db.MetaKV:
		return linkSkipNone, importMeta(ctx, tx, rec, opts)
	case *db.EmbeddingArtifactExport:
		return linkSkipNone, importEmbeddingArtifact(ctx, tx, rec)
	case *db.RootKeyPin:
		active := 1
		if rec.Retired {
			active = 0
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO federation_root_keys(project_uid,authority_uid,key_id,public_key,active) VALUES(?,?,?, ?,?)`, rec.ProjectUID, rec.AuthorityUID, rec.KeyID, base64.StdEncoding.EncodeToString(rec.PublicKey), active)
		return linkSkipNone, err
	case *db.AttributionReceipt:
		return linkSkipNone, persistReceiptTx(db.WithRelayStateCapture(ctx), tx, *rec, nil, false)
	case *db.EntityProvenance:
		_, err := tx.ExecContext(ctx, `INSERT INTO federation_entity_provenance(project_uid,kind,entity_uid,event_uid) VALUES(?,?,?,?)`, rec.ProjectUID, rec.Kind, rec.EntityUID, rec.EventUID)
		return linkSkipNone, err
	case *db.Team:
		_, err := tx.ExecContext(ctx, `INSERT INTO teams(uid,name,revision) VALUES(?,?,?)`, rec.UID, rec.Name, rec.Revision)
		return linkSkipNone, err
	case *db.TeamMembership:
		_, err := tx.ExecContext(ctx, `INSERT INTO team_memberships(team_uid,actor) VALUES(?,?)`, rec.TeamUID, rec.Actor)
		return linkSkipNone, err
	case *db.ProjectAccessPolicy:
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_access_policies(project_uid,visibility,revision) VALUES(?,?,?)`, rec.ProjectUID, rec.Visibility, rec.Revision); err != nil {
			return linkSkipNone, err
		}
		for _, teamUID := range rec.TeamUIDs {
			if _, err := tx.ExecContext(ctx, `INSERT INTO project_access_teams(project_uid,team_uid) VALUES(?,?)`, rec.ProjectUID, teamUID); err != nil {
				return linkSkipNone, err
			}
		}
		return linkSkipNone, nil
	case *db.ProjectExport:
		return linkSkipNone, importProject(ctx, tx, rec)
	case *db.AliasExport:
		return linkSkipNone, importAlias(ctx, tx, rec)
	case *db.IssueSyncBindingExport:
		return linkSkipNone, importIssueSyncBinding(ctx, tx, rec, opts.PreserveIssueSyncBindingEnabled)
	case *db.IssueSyncStatusExport:
		return linkSkipNone, importIssueSyncStatus(ctx, tx, rec, opts.PreserveIssueSyncBindingEnabled && !opts.MergeProject)
	case *db.RecurrenceExport:
		return linkSkipNone, importRecurrence(ctx, tx, rec)
	case *db.IssueExport:
		return linkSkipNone, importIssue(ctx, tx, rec)
	case *db.IssueEmbeddingExport:
		return linkSkipNone, importIssueEmbedding(ctx, tx, rec)
	case *db.CommentExport:
		return linkSkipNone, importComment(ctx, tx, rec)
	case *db.IssueLabelExport:
		return linkSkipNone, importLabel(ctx, tx, rec)
	case *db.LinkExport:
		return importLink(ctx, tx, rec, opts.MergeProject)
	case *db.ImportMappingExport:
		return importMapping(ctx, tx, rec, skippedLinkIDs, opts.PreserveIssueSyncBindingEnabled && !opts.MergeProject)
	case *db.ExternalFieldMappingExport:
		return linkSkipNone, importExternalFieldMapping(ctx, tx, rec, opts.MergeProject)
	case *db.ExternalRootBindingExport:
		return linkSkipNone, importExternalRootBinding(
			ctx, tx, rec, opts.PreserveExternalRootBindingsEnabled,
		)
	case *db.ExternalFieldStateExport:
		return linkSkipNone, importExternalFieldState(ctx, tx, rec)
	case *db.RelayOutboxExport, *db.RelayInboxExport, *db.RelayCursorExport:
		return linkSkipNone, importRelayState(ctx, tx, rec)
	case *db.FederationBindingExport:
		return linkSkipNone, importFederationBinding(ctx, tx, rec)
	case *db.FederationSyncStatusExport:
		return linkSkipNone, importFederationSyncStatus(ctx, tx, rec)
	case *db.FederationQuarantineExport:
		return linkSkipNone, importFederationQuarantine(ctx, tx, rec)
	case *db.FederationEnrollmentExport:
		return linkSkipNone, importFederationEnrollment(ctx, tx, rec)
	case *db.IssueClaimExport:
		return linkSkipNone, importIssueClaim(ctx, tx, rec)
	case *db.PendingClaimRequestExport:
		return linkSkipNone, importPendingClaimRequest(ctx, tx, rec, opts)
	case *db.EventExport:
		return linkSkipNone, importEvent(ctx, tx, rec, opts)
	case *db.PurgeLogExport:
		return linkSkipNone, importPurgeLog(ctx, tx, rec)
	case *db.ProjectPurgeLogExport:
		return linkSkipNone, importProjectPurgeLog(ctx, tx, rec)
	case *db.SequenceExport:
		return linkSkipNone, upsertSequence(ctx, tx, rec.Name, rec.Seq)
	default:
		// ValidateImportRecords rejects unknown types before the transaction
		// opens; this arm exists so a future payload type cannot be replayed
		// silently.
		return linkSkipNone, fmt.Errorf("import: unsupported record type %T", r)
	}
}

func importMeta(ctx context.Context, tx *sql.Tx, m *db.MetaKV, opts db.ImportOptions) error {
	// Always ignore the source's export_version/schema_version; ImportReplay
	// stamps the current schema_version after the loop (recordImportSchemaVersion).
	if m.Key == "export_version" || m.Key == "schema_version" {
		return nil
	}
	// --new-instance keeps the target's instance_uid (the value db.Open wrote).
	if m.Key == "instance_uid" && opts.NewInstance {
		_, err := tx.ExecContext(ctx, `INSERT INTO meta(key,value) SELECT ?,'' WHERE EXISTS (SELECT 1 FROM meta WHERE key='instance_uid' AND value<>?) ON CONFLICT(key) DO NOTHING`, db.FormerInstanceUIDMetaPrefix+m.Value, m.Value)
		return wrapImportErr(db.ImportKindMeta, err)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES(?, ?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		m.Key, m.Value)
	return wrapImportErr(db.ImportKindMeta, err)
}

func importProject(ctx context.Context, tx *sql.Tx, p *db.ProjectExport) error {
	// Envelopes are untrusted input: hold imported names to the same rule
	// the daemon's create/rename handlers enforce, or a crafted export
	// could land a project name with control characters that every CLI/TUI
	// surface (including cross-project qualified refs) would echo to the
	// terminal. Names from a kata-produced envelope already passed this
	// gate at creation time, so cutover replays are unaffected. %q keeps
	// the hostile name escaped inside the error itself.
	if err := config.ValidateProjectName(p.Name); err != nil {
		return wrapImportErr(db.ImportKindProject,
			fmt.Errorf("project %d name %q: %w", p.ID, p.Name, err))
	}
	// The system project is identified by UID+name; preserve it verbatim so the
	// post-loop ensureSystemProject treats it as already present.
	if p.UID == db.SystemProjectUID && p.Name == db.SystemProjectName {
		metadata := p.Metadata
		if len(metadata) == 0 {
			metadata = jsontext.Value(`{}`)
		}
		revision := p.Revision
		if revision == 0 {
			revision = 1
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO projects(id, uid, name, created_at, deleted_at, metadata, revision)
			 VALUES(?, ?, ?, ?, ?, ?, ?)`,
			p.ID, p.UID, p.Name, p.CreatedAt, p.DeletedAt, string(metadata), revision)
		return wrapImportErr(db.ImportKindProject, err)
	}
	original := p.Name
	name, renamed, err := uniqueProjectName(ctx, tx, p.ID, p.Name)
	if err != nil {
		return err
	}
	if renamed {
		fmt.Fprintf(os.Stderr, "note: project #%d renamed from %q to %q during import\n", p.ID, original, name)
	}
	metadata := p.Metadata
	if len(metadata) == 0 {
		metadata = jsontext.Value(`{}`)
	}
	revision := p.Revision
	if revision == 0 {
		revision = 1
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO projects(id, uid, name, created_at, deleted_at, metadata, revision)
		 VALUES(?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.UID, name, p.CreatedAt, p.DeletedAt, string(metadata), revision)
	return wrapImportErr(db.ImportKindProject, err)
}

func importAlias(ctx context.Context, tx *sql.Tx, a *db.AliasExport) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO project_aliases(id, project_id, alias_identity, alias_kind, created_at)
		 VALUES(?, ?, ?, ?, ?)`,
		a.ID, a.ProjectID, a.AliasIdentity, a.AliasKind, a.CreatedAt)
	return wrapImportErr(db.ImportKindProjectAlias, err)
}

func importIssueSyncBinding(ctx context.Context, tx *sql.Tx, b *db.IssueSyncBindingExport, preserveEnabled bool) error {
	config := b.Config
	if !preserveEnabled {
		var err error
		config, err = db.PublicIssueSyncConfig(config)
		if err != nil {
			return err
		}
	}
	enabled := 0
	if preserveEnabled && b.Enabled {
		enabled = 1
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO issue_sync_bindings(
		   id, project_id, provider, source_key, remote_id, display_name, config_json,
		   enabled, interval_seconds, last_cursor_at, created_at, updated_at
		 )
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.ID, b.ProjectID, b.Provider, b.SourceKey, b.RemoteID, b.DisplayName,
		string(config), enabled, b.IntervalSeconds, b.LastCursorAt, b.CreatedAt,
		b.UpdatedAt)
	return wrapImportErr(db.ImportKindIssueSyncBinding, err)
}

func importIssueSyncStatus(ctx context.Context, tx *sql.Tx, s *db.IssueSyncStatusExport, preserveClaim bool) error {
	var startedAt *string
	if preserveClaim {
		startedAt = s.SyncStartedAt
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO issue_sync_status(
		   binding_id, project_id, sync_started_at, last_attempt_at,
		   last_success_at, last_error_at, last_error,
		   last_created, last_updated, last_unchanged, last_comments
		 )
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.BindingID, s.ProjectID, startedAt, s.LastAttemptAt,
		s.LastSuccessAt, s.LastErrorAt, s.LastError, s.LastCreated,
		s.LastUpdated, s.LastUnchanged, s.LastComments)
	return wrapImportErr(db.ImportKindIssueSyncStatus, err)
}

func importRecurrence(ctx context.Context, tx *sql.Tx, rc *db.RecurrenceExport) error {
	labels := rc.TemplateLabels
	if len(labels) == 0 {
		labels = jsontext.Value(`[]`)
	}
	metadata := rc.TemplateMetadata
	if len(metadata) == 0 {
		metadata = jsontext.Value(`{}`)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO recurrences
		   (id, uid, project_id, rrule, dtstart, timezone,
		    template_title, template_body, template_owner, template_priority,
		    template_labels, template_metadata,
		    next_occurrence_key, last_materialized_uid,
		    author, revision, created_at, updated_at, deleted_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rc.ID, rc.UID, rc.ProjectID, rc.RRule, rc.DTStart, rc.Timezone,
		rc.TemplateTitle, rc.TemplateBody, rc.TemplateOwner, rc.TemplatePriority,
		string(labels), string(metadata),
		rc.NextOccurrenceKey, rc.LastMaterializedUID,
		rc.Author, rc.Revision, rc.CreatedAt, rc.UpdatedAt, rc.DeletedAt)
	return wrapImportErr(db.ImportKindRecurrence, err)
}

func importIssue(ctx context.Context, tx *sql.Tx, i *db.IssueExport) error {
	if i.ShortID == "" {
		return fmt.Errorf("import issue %d: missing short_id (older envelopes must go through cutover)", i.ID)
	}
	metadata := i.Metadata
	if len(metadata) == 0 {
		metadata = jsontext.Value(`{}`)
	}
	revision := i.Revision
	if revision == 0 {
		revision = 1
	}
	if i.OccurrenceKey != nil && i.RecurrenceUID == nil && i.RecurrenceID == nil {
		return fmt.Errorf("import issue %d (uid=%s): occurrence_key set without recurrence_uid", i.ID, i.UID)
	}
	recurrenceID := i.RecurrenceID
	if i.RecurrenceUID != nil {
		var resolvedID int64
		if qErr := tx.QueryRowContext(ctx,
			`SELECT id FROM recurrences WHERE uid = ?`, *i.RecurrenceUID,
		).Scan(&resolvedID); qErr != nil {
			return fmt.Errorf("import issue %d: recurrence_uid %q not found: %w", i.ID, *i.RecurrenceUID, qErr)
		}
		if i.RecurrenceID != nil && *i.RecurrenceID != resolvedID {
			return fmt.Errorf("import issue %d: recurrence_uid %q resolves to id %d, but record carries recurrence_id %d",
				i.ID, *i.RecurrenceUID, resolvedID, *i.RecurrenceID)
		}
		recurrenceID = &resolvedID
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO issues(id, uid, project_id, short_id, title, body, status, closed_reason, owner, assignment_expires_on, priority, author,
		                    created_at, updated_at, closed_at, deleted_at, metadata, revision, content_revision,
		                    recurrence_id, occurrence_key)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		i.ID, i.UID, i.ProjectID, i.ShortID, i.Title, i.Body, i.Status, i.ClosedReason,
		i.Owner, i.AssignmentExpiresOn, i.Priority, i.Author, i.CreatedAt, i.UpdatedAt, i.ClosedAt, i.DeletedAt,
		string(metadata), revision, i.ContentRevision, recurrenceID, i.OccurrenceKey)
	return wrapImportErr(db.ImportKindIssue, err)
}

// importIssueEmbedding skips legacy vector records. Pre-v23 exports carry
// issue_embedding envelopes; vectors are now derived state in the sidecar
// index, rebuilt by the embedding reconciler after import, so the record is
// acknowledged and dropped rather than erroring old archives.
func importIssueEmbedding(_ context.Context, _ *sql.Tx, _ *db.IssueEmbeddingExport) error {
	return nil
}

func importComment(ctx context.Context, tx *sql.Tx, c *db.CommentExport) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO comments(id, uid, issue_id, author, body, created_at, teammate, reply_to_uid, reply_kind, edited_at) VALUES(?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''))`,
		c.ID, c.UID, c.IssueID, c.Author, c.Body, c.CreatedAt, c.Teammate, c.ReplyToUID, c.ReplyKind, c.EditedAt)
	return wrapImportErr(db.ImportKindComment, err)
}

func importLabel(ctx context.Context, tx *sql.Tx, l *db.IssueLabelExport) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO issue_labels(issue_id, label, author, created_at) VALUES(?, ?, ?, ?)`,
		l.IssueID, l.Label, l.Author, l.CreatedAt)
	return wrapImportErr(db.ImportKindIssueLabel, err)
}

// importLink applies one link record. Project-filtered envelopes may carry
// links whose peer issue is omitted (cross-project edges export from both
// sides); such records are skipped — the peer side's envelope re-delivers
// the edge and the natural-key check below makes that re-delivery a no-op.
// Both envelopes of one source DB agree on row ids, so equal natural key
// implies equal id and the id-preserving INSERT can never collide.
func importLink(ctx context.Context, tx *sql.Tx, lk *db.LinkExport, mergeProject bool) (linkSkip, error) {
	var present int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM issues WHERE id IN (?, ?)`,
		lk.FromIssueID, lk.ToIssueID).Scan(&present); err != nil {
		return linkSkipNone, wrapImportErr(db.ImportKindLink, err)
	}
	if present != 2 {
		return linkSkipMissingPeer, nil
	}
	var dup int
	// Storage canonicalizes related from<to, so the swapped arm only matters for non-canonical foreign envelopes.
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM links
		  WHERE type = ?
		    AND ((from_issue_uid = ? AND to_issue_uid = ?)
		      OR (type = 'related' AND from_issue_uid = ? AND to_issue_uid = ?))`,
		lk.Type, lk.FromIssueUID, lk.ToIssueUID, lk.ToIssueUID, lk.FromIssueUID).Scan(&dup); err != nil {
		return linkSkipNone, wrapImportErr(db.ImportKindLink, err)
	}
	if dup > 0 {
		return linkSkipDuplicate, nil
	}
	// A merge can link the imported project to one already in the target.
	// It leaves out what an ordinary link write refuses: a relay cannot
	// deliver a link between projects, and a parent link must not close a
	// cycle with the links the target already holds. The rest of the project
	// still merges. A full restore keeps the links it exported.
	if mergeProject {
		if lk.Type == "parent" {
			// A task has one parent. Snapshots taken before and after a
			// reparent disagree, and the target keeps the parent it holds.
			var hasParent bool
			if err := tx.QueryRowContext(ctx,
				`SELECT EXISTS(SELECT 1 FROM links WHERE type = 'parent' AND from_issue_id = ?)`,
				lk.FromIssueID).Scan(&hasParent); err != nil {
				return linkSkipNone, wrapImportErr(db.ImportKindLink, err)
			}
			if hasParent {
				return linkSkipSecondParent, nil
			}
			if err := assertNoParentCycleTx(ctx, tx, lk.FromIssueID, lk.ToIssueID); errors.Is(err, db.ErrParentCycle) {
				return linkSkipParentCycle, nil
			} else if err != nil {
				return linkSkipNone, fmt.Errorf("project merge parent link from issue %s to %s: %w", lk.FromIssueUID, lk.ToIssueUID, err)
			}
		}
		// Historical links may predate connecting both projects to their hub.
		var mismatch *db.LinkServerMismatchError
		if err := ensureRelayLinkBoundaryTx(ctx, tx, lk.FromIssueID, lk.ToIssueID); errors.Is(err, db.ErrFederationCrossProjectBoundary) {
			return linkSkipUndeliverable, nil
		} else if err != nil && !errors.As(err, &mismatch) {
			return linkSkipNone, fmt.Errorf("project merge link between issues %s and %s: %w", lk.FromIssueUID, lk.ToIssueUID, err)
		}
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO links(id, from_issue_id, from_issue_uid, to_issue_id, to_issue_uid, type, author, created_at)
		 VALUES(
		   ?, ?,
		   COALESCE(NULLIF(?, ''), (SELECT uid FROM issues WHERE id = ?)),
		   ?,
		   COALESCE(NULLIF(?, ''), (SELECT uid FROM issues WHERE id = ?)),
		   ?, ?, ?
		 )`,
		lk.ID, lk.FromIssueID, lk.FromIssueUID, lk.FromIssueID,
		lk.ToIssueID, lk.ToIssueUID, lk.ToIssueID, lk.Type, lk.Author, lk.CreatedAt)
	return linkSkipNone, wrapImportErr(db.ImportKindLink, err)
}

func importMapping(ctx context.Context, tx *sql.Tx, m *db.ImportMappingExport, skippedLinkIDs map[int64]struct{}, preserveStatus bool) (linkSkip, error) {

	if m.LinkID != nil {
		if _, skipped := skippedLinkIDs[*m.LinkID]; skipped {
			return linkSkipMapping, nil
		}
	}
	if m.ObjectType == "comment" && m.IssueID != nil && m.CommentID != nil {
		var commentIssueID int64
		if err := tx.QueryRowContext(ctx, `SELECT issue_id FROM comments WHERE id=?`, *m.CommentID).Scan(&commentIssueID); err != nil {
			return linkSkipNone, wrapImportErr(db.ImportKindImportMapping, err)
		}
		if commentIssueID != *m.IssueID {
			return linkSkipNone, wrapImportErr(db.ImportKindImportMapping, fmt.Errorf(
				"%w: comment mapping issue does not own comment", db.ErrExternalRootValidation,
			))
		}
	}
	normalized, err := db.NormalizeIssueStatusExport(*m)
	if err != nil {
		return linkSkipNone, wrapImportErr(db.ImportKindImportMapping, err)
	}
	var raw, at, pending, locator *string
	if preserveStatus {
		raw, at, pending, locator = normalized.ObservedStatus, normalized.ObservedStatusAt, normalized.PendingEventUID, normalized.RemoteLocator
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO import_mappings(id, source, external_id, object_type, project_id, issue_id, comment_id, link_id, label, source_updated_at, imported_at, observed_status,observed_status_at,pending_event_uid,remote_locator)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Source, m.ExternalID, m.ObjectType, m.ProjectID, m.IssueID, m.CommentID,
		m.LinkID, m.Label, m.SourceUpdatedAt, m.ImportedAt, raw, at, pending, locator)
	return linkSkipNone, wrapImportErr(db.ImportKindImportMapping, err)
}

func importExternalFieldMapping(
	ctx context.Context,
	tx *sql.Tx,
	m *db.ExternalFieldMappingExport,
	mergeProject bool,
) error {
	normalized, err := db.NormalizeExternalFieldMappingExport(*m)
	if err != nil {
		return wrapImportErr(db.ImportKindExternalFieldMapping, err)
	}
	m = &normalized
	acceptedKinds, err := json.Marshal(m.AcceptedKinds)
	if err != nil {
		return wrapImportErr(db.ImportKindExternalFieldMapping, err)
	}
	if mergeProject {
		reused, err := reuseProjectMergeExternalFieldMapping(ctx, tx, m, string(acceptedKinds))
		if err != nil {
			return err
		}
		if reused {
			return nil
		}
	}
	active := m.Active
	if mergeProject {
		active = false
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO external_field_mappings(
		connector_instance, kata_field, external_field_id, external_field_name,
		accepted_kinds_json, nullable, writable, schema_revision, active,
		created_at, updated_at
	) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ConnectorInstance, m.KataField, m.ExternalFieldID, m.ExternalFieldName,
		string(acceptedKinds), boolInt(m.Nullable), boolInt(m.Writable),
		m.SchemaRevision, boolInt(active), m.CreatedAt, m.UpdatedAt)
	return wrapImportErr(db.ImportKindExternalFieldMapping, err)
}

func reuseProjectMergeExternalFieldMapping(
	ctx context.Context,
	tx *sql.Tx,
	m *db.ExternalFieldMappingExport,
	acceptedKinds string,
) (bool, error) {
	var mappingID int64
	var externalFieldName, storedKinds, updatedAt string
	var nullable, writable int
	err := tx.QueryRowContext(ctx, `SELECT id, external_field_name, accepted_kinds_json,
		       nullable, writable, updated_at
		FROM external_field_mappings
		WHERE connector_instance = ? AND kata_field = ? AND external_field_id = ?
		  AND schema_revision = ? AND created_at = ?`,
		m.ConnectorInstance, m.KataField, m.ExternalFieldID, m.SchemaRevision, m.CreatedAt,
	).Scan(&mappingID, &externalFieldName, &storedKinds, &nullable, &writable, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, wrapImportErr(db.ImportKindExternalFieldMapping, err)
	}
	if externalFieldName != m.ExternalFieldName || storedKinds != acceptedKinds ||
		nullable != boolInt(m.Nullable) || writable != boolInt(m.Writable) {
		return false, fmt.Errorf("import %s: project merge mapping identity conflicts with target descriptor",
			db.ImportKindExternalFieldMapping)
	}
	storedUpdatedAt, err := parseSQLiteTimestamp(updatedAt)
	if err != nil {
		return false, wrapImportErr(db.ImportKindExternalFieldMapping, err)
	}
	if m.UpdatedAt.After(storedUpdatedAt) {
		if _, err := tx.ExecContext(ctx,
			`UPDATE external_field_mappings SET updated_at=? WHERE id=?`, m.UpdatedAt, mappingID); err != nil {
			return false, wrapImportErr(db.ImportKindExternalFieldMapping, err)
		}
	}
	return true, nil
}

func importExternalRootBinding(
	ctx context.Context,
	tx *sql.Tx,
	b *db.ExternalRootBindingExport,
	preserveEnabled bool,
) error {
	if err := db.ValidateExternalRootBindingReplayIdentity(*b); err != nil {
		return wrapImportErr(db.ImportKindExternalRootBinding, err)
	}
	var projectID, issueID, rootMappingID int64
	err := tx.QueryRowContext(ctx, `SELECT p.id, i.id, rm.id
		FROM projects p
		JOIN issues i ON i.project_id = p.id
		JOIN import_mappings rm
		  ON rm.project_id = p.id AND rm.issue_id = i.id AND rm.object_type = 'issue'
		WHERE p.uid = ? AND i.uid = ? AND rm.source = ? AND rm.external_id = ?`,
		b.ProjectUID, b.IssueUID, b.RootMappingSource, b.RootMappingExternalID,
	).Scan(&projectID, &issueID, &rootMappingID)
	if err != nil {
		return wrapImportErr(db.ImportKindExternalRootBinding, err)
	}
	var invalidCommentMappings int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*)
		FROM import_mappings m
		LEFT JOIN comments c ON c.id = m.comment_id
		WHERE m.project_id = ? AND m.object_type = 'comment'
		  AND m.source = 'connector:' || ? || ':binding:' || ?
		  AND (m.issue_id IS NULL OR m.comment_id IS NULL OR m.issue_id != ?
		       OR c.issue_id IS NULL OR c.issue_id != m.issue_id)`,
		projectID, b.ConnectorInstance, b.UID, issueID,
	).Scan(&invalidCommentMappings); err != nil {
		return wrapImportErr(db.ImportKindExternalRootBinding, err)
	}
	if invalidCommentMappings != 0 {
		return wrapImportErr(db.ImportKindExternalRootBinding, fmt.Errorf(
			"%w: external comment mapping does not belong to its binding issue", db.ErrExternalRootValidation,
		))
	}
	if b.Active {
		var readOnlySpoke int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM federation_bindings
			WHERE project_id = ? AND role = ? AND enabled = 1 AND push_enabled = 0 LIMIT 1`,
			projectID, db.FederationRoleSpoke).Scan(&readOnlySpoke)
		if err == nil {
			return wrapImportErr(db.ImportKindExternalRootBinding, db.ErrExternalRootFederationConflict)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return wrapImportErr(db.ImportKindExternalRootBinding, err)
		}
		if err := rejectIssueSyncManagedExternalRootTx(ctx, tx, projectID, issueID); err != nil {
			return wrapImportErr(db.ImportKindExternalRootBinding, err)
		}
	}
	receiveCommentsAfter := time.Time{}
	if b.ReceiveCommentsAfter != nil {
		receiveCommentsAfter = *b.ReceiveCommentsAfter
	}
	if err := db.ValidateCreateExternalRootBindingParams(db.CreateExternalRootBindingParams{
		ProjectID: projectID, IssueID: issueID, ConnectorInstance: b.ConnectorInstance,
		ExternalRootKey: b.ExternalRootKey, ExternalAccountKey: b.ExternalAccountKey,
		Actor: "import-replay", ReceiveCommentsAfter: receiveCommentsAfter,
		PublishComments: b.PublishComments, PublishCommentsAfter: b.PublishCommentsAfter,
	}); err != nil {
		return wrapImportErr(db.ImportKindExternalRootBinding, err)
	}
	if err := rejectExternalRootAccountIdentityChange(
		ctx, tx, b.ConnectorInstance, b.ExternalAccountKey,
	); err != nil {
		return wrapImportErr(db.ImportKindExternalRootBinding, err)
	}
	// Replay has already acquired SQLite's writer boundary while inserting the
	// project envelope. Check all retained history before inserting so merge
	// cannot assign a connector root to a different issue.
	var historicalIssueID int64
	historyErr := tx.QueryRowContext(ctx, `SELECT issue_id FROM external_root_bindings
		WHERE connector_instance = ? AND external_root_key = ? ORDER BY id LIMIT 1`,
		b.ConnectorInstance, b.ExternalRootKey).Scan(&historicalIssueID)
	if historyErr == nil && historicalIssueID != issueID {
		return wrapImportErr(db.ImportKindExternalRootBinding, db.ErrExternalRootAlreadyBound)
	}
	if historyErr != nil && !errors.Is(historyErr, sql.ErrNoRows) {
		return wrapImportErr(db.ImportKindExternalRootBinding, historyErr)
	}
	if b.PendingCommentUID != "" {
		var count int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM comments WHERE uid = ? AND issue_id = ?`,
			b.PendingCommentUID, issueID).Scan(&count); err != nil {
			return wrapImportErr(db.ImportKindExternalRootBinding, err)
		}
		if count != 1 {
			return fmt.Errorf("import %s: pending comment %q not found for issue %q",
				db.ImportKindExternalRootBinding, b.PendingCommentUID, b.IssueUID)
		}
	}
	enabled := b.Enabled
	pausedReason := b.PausedReason
	if b.Active && !preserveEnabled {
		enabled = false
		if b.Enabled {
			pausedReason = "restore_reconfirmation_required"
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO external_root_bindings(
		uid, project_id, issue_id, root_mapping_id, connector_instance,
		external_root_key, external_account_key, active, enabled, paused_reason,
		receive_comments, receive_comments_after, publish_comments,
		publish_comments_after, complete_external, claim_token, claim_started_at,
		last_external_state, last_external_revision, pending_comment_uid,
		pending_comment_started_at, last_attempt_at, last_success_at, last_error_at,
		last_error, consecutive_failures, next_attempt_at, created_at, updated_at,
		unbound_at
	) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.UID, projectID, issueID, rootMappingID, b.ConnectorInstance,
		b.ExternalRootKey, b.ExternalAccountKey, boolInt(b.Active), boolInt(enabled),
		pausedReason, boolInt(b.ReceiveComments), sqliteExternalRootFrontier(b.ReceiveCommentsAfter),
		boolInt(b.PublishComments), sqliteExternalRootFrontier(b.PublishCommentsAfter), boolInt(b.CompleteExternal),
		b.LastExternalState, b.LastExternalRevision, b.PendingCommentUID,
		b.PendingCommentStartedAt, b.LastAttemptAt, b.LastSuccessAt, b.LastErrorAt,
		b.LastError, b.ConsecutiveFailures, b.NextAttemptAt, b.CreatedAt, b.UpdatedAt,
		b.UnboundAt)
	return wrapImportErr(db.ImportKindExternalRootBinding, err)
}

func sqliteExternalRootFrontier(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UTC().Format(sqliteCommentTimeFormat)
}

func importExternalFieldState(ctx context.Context, tx *sql.Tx, s *db.ExternalFieldStateExport) error {
	if err := db.ValidateExternalFieldStateExport(*s); err != nil {
		return wrapImportErr(db.ImportKindExternalFieldState, err)
	}
	var bindingID, mappingID int64
	var bindingConnector string
	if err := tx.QueryRowContext(ctx, `SELECT b.id, m.id, b.connector_instance
		FROM external_root_bindings b
		JOIN external_field_mappings m
		  ON m.connector_instance = ? AND m.kata_field = ?
		 AND m.external_field_id = ? AND m.schema_revision = ? AND m.created_at = ?
		WHERE b.uid = ?`,
		s.MappingConnectorInstance, s.MappingKataField, s.MappingExternalFieldID,
		s.MappingSchemaRevision, s.MappingCreatedAt, s.BindingUID,
	).Scan(&bindingID, &mappingID, &bindingConnector); err != nil {
		return wrapImportErr(db.ImportKindExternalFieldState, err)
	}
	if bindingConnector != s.MappingConnectorInstance {
		return wrapImportErr(db.ImportKindExternalFieldState, fmt.Errorf(
			"%w: field state mapping connector does not match binding", db.ErrExternalRootValidation,
		))
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO external_field_states(
		binding_id, mapping_id, baseline_json, conflicted, conflict_kata,
		conflict_external, conflict_at, updated_at
	) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		bindingID, mappingID, nullableRawJSON(s.Baseline), boolInt(s.Conflicted),
		nullableRawJSON(s.ConflictKata), nullableRawJSON(s.ConflictExternal),
		s.ConflictAt, s.UpdatedAt)
	return wrapImportErr(db.ImportKindExternalFieldState, err)
}

func nullableRawJSON(value jsontext.Value) any {
	if len(value) == 0 {
		return nil
	}
	return string(value)
}

func importFederationBinding(ctx context.Context, tx *sql.Tx, b *db.FederationBindingExport) error {
	enabled := 0
	if b.Enabled {
		enabled = 1
	}
	pushEnabled := 0
	if b.PushEnabled {
		pushEnabled = 1
	}
	actor := strings.TrimSpace(b.Actor)
	if b.Role == string(db.FederationRoleSpoke) && pushEnabled == 1 && actor == "" {
		pushEnabled = 0
	}
	allowInsecure := 0
	if b.AllowInsecure {
		allowInsecure = 1
	}
	raw, err := db.EncodeRelayBindingConfig(b.RelayConfig)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO federation_bindings(
		   project_id, role, hub_url, hub_project_id, hub_project_uid,
		   replay_horizon_event_id, pull_cursor_event_id, push_enabled,
		   push_cursor_event_id, bound_actor, allow_insecure, enabled,
		   created_at, updated_at, last_sync_at, relay_config
		 )
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.ProjectID, b.Role, b.HubURL, b.HubProjectID, b.HubProjectUID,
		b.ReplayHorizonEventID, b.PullCursorEventID, pushEnabled,
		b.PushCursorEventID, actor, allowInsecure, enabled,
		b.CreatedAt, b.UpdatedAt, b.LastSyncAt, raw)
	return wrapImportErr(db.ImportKindFederationBinding, err)
}

func importFederationSyncStatus(ctx context.Context, tx *sql.Tx, s *db.FederationSyncStatusExport) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO federation_sync_status(
		   project_id, last_pull_started_at, last_pull_success_at,
		   last_push_started_at, last_push_success_at,
		   last_error_at, last_error, last_reset_at
		 )
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		s.ProjectID, s.LastPullStartedAt, s.LastPullSuccessAt,
		s.LastPushStartedAt, s.LastPushSuccessAt,
		s.LastErrorAt, s.LastError, s.LastResetAt)
	return wrapImportErr(db.ImportKindFederationSyncStatus, err)
}

func importFederationQuarantine(ctx context.Context, tx *sql.Tx, q *db.FederationQuarantineExport) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO federation_quarantine(
		   id, project_id, direction, first_event_id, last_event_id,
		   event_uids, error, created_at, skipped_at, skipped_by, skip_reason
		 )
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		q.ID, q.ProjectID, q.Direction, q.FirstEventID, q.LastEventID,
		string(q.EventUIDs), q.Error, q.CreatedAt, q.SkippedAt, q.SkippedBy, q.SkipReason)
	return wrapImportErr(db.ImportKindFederationQuarantine, err)
}

func importFederationEnrollment(ctx context.Context, tx *sql.Tx, e *db.FederationEnrollmentExport) error {
	actor := strings.TrimSpace(e.Actor)
	if actor == "" {
		actor = "legacy-federation"
		e.Capabilities = "pull"
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO federation_enrollments(
		   id, token_hash, spoke_instance_uid, project_id, capabilities,
		   bound_actor, allow_adoption_snapshot_authors,
		   adoption_baseline_open, adoption_baseline_next_source_event_id,
		   adoption_baseline_end_source_event_id,
		   created_at, updated_at, revoked_at,relay_binding_uid,relay_protocol_version,parent_token_id,relay_reset_epoch,relay_serve_downstream
		 )
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,?,?,?,?,?)`,
		e.ID, e.TokenHash, e.SpokeInstanceUID, e.ProjectID, e.Capabilities,
		actor, e.AllowAdoptionSnapshotAuthors, e.AdoptionBaselineOpen,
		e.AdoptionBaselineNextSourceEventID, e.AdoptionBaselineEndSourceEventID,
		e.CreatedAt, e.UpdatedAt, e.RevokedAt, e.RelayBindingUID, e.RelayProtocolVersion, e.ParentTokenID, relayExportEpoch(e.RelayResetEpoch), e.RelayServeDownstream)
	return wrapImportErr(db.ImportKindFederationEnrollment, err)
}

func importIssueClaim(ctx context.Context, tx *sql.Tx, c *db.IssueClaimExport) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO issue_claims(
		   id, claim_uid, project_id, issue_id, issue_uid, holder,
		   holder_instance_uid, client_kind, purpose, claim_kind,
		   acquired_at, expires_at, released_at, release_reason, revision, updated_at
		 )
		 VALUES(
		   ?, ?, ?, ?,
		   COALESCE(NULLIF(?, ''), (SELECT uid FROM issues WHERE id = ?)),
		   ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		 )`,
		c.ID, c.ClaimUID, c.ProjectID, c.IssueID,
		c.IssueUID, c.IssueID,
		c.Holder, c.HolderInstanceUID, c.ClientKind, c.Purpose,
		c.ClaimKind, c.AcquiredAt, c.ExpiresAt, c.ReleasedAt,
		c.ReleaseReason, c.Revision, c.UpdatedAt)
	return wrapImportErr(db.ImportKindIssueClaim, err)
}

func importPendingClaimRequest(ctx context.Context, tx *sql.Tx, r *db.PendingClaimRequestExport, opts db.ImportOptions) error {
	if opts.DedupeLegacyActivePendingClaims && r.RejectedAt == nil && r.ResolvedAt == nil {
		skip, err := skipLegacyDuplicateActivePendingClaim(ctx, tx, r)
		if err != nil {
			return wrapImportErr(db.ImportKindPendingClaimRequest, err)
		}
		if skip {
			return nil
		}
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO pending_claim_requests(
		   id, request_uid, project_id, issue_id, issue_uid, holder,
		   holder_instance_uid, client_kind, claim_kind, ttl_seconds, purpose, requested_at, last_attempt_at,
		   last_error, rejected_at, resolved_at
		 )
		 VALUES(
		   ?, ?, ?, ?,
		   COALESCE(NULLIF(?, ''), (SELECT uid FROM issues WHERE id = ?)),
		   ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		 )`,
		r.ID, r.RequestUID, r.ProjectID, r.IssueID,
		r.IssueUID, r.IssueID,
		r.Holder, r.HolderInstanceUID, r.ClientKind, r.ClaimKind, r.TTLSeconds,
		r.Purpose, r.RequestedAt, r.LastAttemptAt, r.LastError, r.RejectedAt,
		r.ResolvedAt)
	return wrapImportErr(db.ImportKindPendingClaimRequest, err)
}

// skipLegacyDuplicateActivePendingClaim returns true if a pre-v12 source
// carries a pending_claim_requests row whose (issue_uid, holder_instance_uid,
// holder, client_kind, still-active) tuple already exists in the target. Pre-
// v12 schemas lacked the uniqueness constraint and could carry duplicates that
// would trip the current schema's enforcement on insert; current-version
// streams skip this dedupe entirely.
func skipLegacyDuplicateActivePendingClaim(ctx context.Context, tx *sql.Tx, rec *db.PendingClaimRequestExport) (bool, error) {
	var existingID int64
	err := tx.QueryRowContext(ctx, `
		SELECT id
		  FROM pending_claim_requests
		 WHERE issue_uid = COALESCE(NULLIF(?, ''), (SELECT uid FROM issues WHERE id = ?))
		   AND holder_instance_uid = ?
		   AND holder = ?
		   AND client_kind = ?
		   AND rejected_at IS NULL
		   AND resolved_at IS NULL
		 ORDER BY requested_at ASC, id ASC
		 LIMIT 1`,
		rec.IssueUID, rec.IssueID, rec.HolderInstanceUID, rec.Holder, rec.ClientKind).Scan(&existingID)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, err
}

func importEvent(ctx context.Context, tx *sql.Tx, e *db.EventExport, opts db.ImportOptions) error {
	if err := fillEventIssueUIDs(ctx, tx, e); err != nil {
		return err // raw: preserves the "corrupt_event_fk: …" prefix asserted by import_test.go
	}
	currentProjectName, projectUID, err := importedEventProjectIdentity(ctx, tx, e)
	if err != nil {
		return err
	}
	projectName, err := db.ReplayEventProjectName(e, currentProjectName, opts.RecomputeEventContentHash)
	if err != nil {
		return err
	}
	if err := db.PrepareReplayEvent(e, projectUID, projectName, opts.RecomputeEventContentHash); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO events(id, uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid, related_issue_id, related_issue_uid,
		                    type, actor, payload, hlc_physical_ms, hlc_counter, content_hash, created_at)
		 VALUES(
		   ?, ?, ?, ?, ?, ?,
		   COALESCE(?, (SELECT uid FROM issues WHERE id = ?)),
		   ?,
		   COALESCE(?, (SELECT uid FROM issues WHERE id = ?)),
		   ?, ?, ?, ?, ?, ?, ?
		)`,
		e.ID, e.UID, e.OriginInstanceUID,
		e.ProjectID, projectName, e.IssueID,
		stringPtrValue(e.IssueUID), e.IssueID,
		e.RelatedIssueID,
		stringPtrValue(e.RelatedIssueUID), e.RelatedIssueID,
		e.Type, e.Actor, string(e.Payload),
		e.HLCPhysicalMS, e.HLCCounter, e.ContentHash, e.CreatedAt)
	return wrapImportErr(db.ImportKindEvent, err)
}

func importPurgeLog(ctx context.Context, tx *sql.Tx, pl *db.PurgeLogExport) error {
	projectName, err := importedProjectName(ctx, tx, pl.ProjectID, pl.ProjectName)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO purge_log(id, uid, origin_instance_uid, project_id, purged_issue_id, issue_uid, project_uid, project_name, short_id, issue_title,
		                       issue_author, comment_count, link_count, label_count, event_count,
		                       events_deleted_min_id, events_deleted_max_id, purge_reset_after_event_id,
		                       actor, reason, purged_at)
		 VALUES(
		   ?, ?, ?, ?, ?,
		   COALESCE(?, (SELECT uid FROM issues WHERE id = ?)),
		   COALESCE(?, (SELECT uid FROM projects WHERE id = ?)),
		   ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		 )`,
		pl.ID, pl.UID, pl.OriginInstanceUID,
		pl.ProjectID, pl.PurgedIssueID,
		stringPtrValue(pl.IssueUID), pl.PurgedIssueID,
		stringPtrValue(pl.ProjectUID), pl.ProjectID,
		projectName, stringPtrValue(pl.ShortID),
		pl.IssueTitle, pl.IssueAuthor, pl.CommentCount, pl.LinkCount, pl.LabelCount,
		pl.EventCount, pl.EventsDeletedMinID, pl.EventsDeletedMaxID, pl.PurgeResetAfterEventID,
		pl.Actor, pl.Reason, pl.PurgedAt)
	return wrapImportErr(db.ImportKindPurgeLog, err)
}

// importProjectPurgeLog inserts one project_purge_log tombstone. Unlike
// importPurgeLog there are no COALESCE issue/project lookups: the purged
// project row is gone, so the snapshot columns (project_uid, project_name) are
// inserted verbatim. project_purge_log has no FK to projects, so the row stands
// on its own.
func importProjectPurgeLog(ctx context.Context, tx *sql.Tx, pl *db.ProjectPurgeLogExport) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO project_purge_log(id, uid, origin_instance_uid, project_id, project_uid, project_name,
		                               issue_count, event_count, alias_count, comment_count, link_count, label_count,
		                               claim_count, pending_claim_request_count,
		                               events_deleted_min_id, events_deleted_max_id, purge_reset_after_event_id,
		                               actor, reason, purged_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		pl.ID, pl.UID, pl.OriginInstanceUID, pl.ProjectID, stringPtrValue(pl.ProjectUID), pl.ProjectName,
		pl.IssueCount, pl.EventCount, pl.AliasCount, pl.CommentCount, pl.LinkCount, pl.LabelCount,
		pl.ClaimCount, pl.PendingClaimRequestCount,
		pl.EventsDeletedMinID, pl.EventsDeletedMaxID, pl.PurgeResetAfterEventID,
		pl.Actor, pl.Reason, pl.PurgedAt)
	return wrapImportErr(db.ImportKindProjectPurgeLog, err)
}

// ensureSystemProject inserts the system project if no project envelope brought
// it in. Idempotent: if the imported source already shipped a system project
// row, this is a no-op.
func ensureSystemProject(ctx context.Context, tx *sql.Tx) error {
	var exists int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM projects WHERE uid = ? AND name = ?`,
		db.SystemProjectUID, db.SystemProjectName).Scan(&exists); err != nil {
		return fmt.Errorf("check system project after import: %w", err)
	}
	if exists > 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO projects(uid, name)
		VALUES(?, ?)
	`, db.SystemProjectUID, db.SystemProjectName)
	if err != nil {
		return fmt.Errorf("ensure system project after import: %w", err)
	}
	return nil
}

// replayAPITokenProjection rebuilds the api_tokens projection from the
// imported events. Token state is the event log, not a separate snapshot, so
// the import has to re-derive it after every record has landed.
func replayAPITokenProjection(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM api_tokens`); err != nil {
		return fmt.Errorf("clear api_tokens projection: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT e.id, e.type, e.payload, CAST(e.created_at AS TEXT),
		       e.project_name, p.name, p.uid
		  FROM events e
		  JOIN projects p ON p.id = e.project_id
		 WHERE e.type IN ('token.created', 'token.revoked')
		 ORDER BY e.id ASC`)
	if err != nil {
		return fmt.Errorf("read token events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var typ, payload, createdAt, eventProjectName, projectName, projectUID string
		if err := rows.Scan(&id, &typ, &payload, &createdAt, &eventProjectName, &projectName, &projectUID); err != nil {
			return fmt.Errorf("scan token event: %w", err)
		}
		if projectUID != db.SystemProjectUID || projectName != db.SystemProjectName ||
			eventProjectName != db.SystemProjectName {
			return fmt.Errorf("%s event %d must belong to system project %s",
				typ, id, db.SystemProjectName)
		}
		switch typ {
		case "token.created":
			rec, err := db.DecodeReplayTokenCreated([]byte(payload))
			if err != nil {
				return err
			}
			var scopeKind, scopeProjectUID, scopeRootIssueUID any
			if rec.Scope != nil {
				scopeKind = string(rec.Scope.Kind)
				scopeProjectUID = rec.Scope.ProjectUID
				scopeRootIssueUID = rec.Scope.RootIssueUID
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO api_tokens(
					id, token_hash, actor, name, scope_kind, scope_project_uid,
					scope_root_issue_uid, expires_at, created_at
				) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				rec.TokenID, rec.TokenHash, rec.TargetActor, rec.Name, scopeKind,
				scopeProjectUID, scopeRootIssueUID, formatOptionalSQLiteTime(rec.ExpiresAt), createdAt); err != nil {
				return fmt.Errorf("replay token.created %d: %w", rec.TokenID, err)
			}
		case "token.revoked":
			rec, err := db.DecodeReplayTokenRevoked([]byte(payload))
			if err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx,
				`UPDATE api_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`,
				createdAt, rec.TokenID)
			if err != nil {
				return fmt.Errorf("replay token.revoked %d: %w", rec.TokenID, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("replay token.revoked rows affected: %w", err)
			}
			if n == 0 {
				return fmt.Errorf("replay token.revoked %d: token not found", rec.TokenID)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read token event rows: %w", err)
	}
	return nil
}

func uniqueProjectName(ctx context.Context, tx *sql.Tx, projectID int64, name string) (string, bool, error) {
	original := name
	if strings.TrimSpace(name) == "" {
		name = fmt.Sprintf("project-%d", projectID)
		original = name
	}
	if name == db.SystemProjectName {
		name = db.SystemProjectName + "-2"
	}
	for suffix := 1; ; suffix++ {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE name = ?`, name).Scan(&exists); err != nil {
			return "", false, fmt.Errorf("check project name collision: %w", err)
		}
		if exists == 0 {
			return name, name != original, nil
		}
		name = fmt.Sprintf("%s-%d", original, suffix+1)
	}
}

func fillEventIssueUIDs(ctx context.Context, tx *sql.Tx, rec *db.EventExport) error {
	if rec.IssueID != nil && rec.IssueUID == nil {
		issueUID, err := lookupIssueUID(ctx, tx, *rec.IssueID)
		if err != nil {
			return fmt.Errorf("corrupt_event_fk: event %d issue_id %d: %w", rec.ID, *rec.IssueID, err)
		}
		rec.IssueUID = &issueUID
	}
	if rec.RelatedIssueID != nil && rec.RelatedIssueUID == nil {
		issueUID, err := lookupIssueUID(ctx, tx, *rec.RelatedIssueID)
		if err != nil {
			return fmt.Errorf("corrupt_event_fk: event %d related_issue_id %d: %w", rec.ID, *rec.RelatedIssueID, err)
		}
		rec.RelatedIssueUID = &issueUID
	}
	return nil
}

func lookupIssueUID(ctx context.Context, tx *sql.Tx, issueID int64) (string, error) {
	var issueUID string
	if err := tx.QueryRowContext(ctx, `SELECT uid FROM issues WHERE id = ?`, issueID).Scan(&issueUID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", db.ErrNotFound
		}
		return "", err
	}
	return issueUID, nil
}

func importedEventProjectIdentity(ctx context.Context, tx *sql.Tx, rec *db.EventExport) (name string, uid string, err error) {
	err = tx.QueryRowContext(ctx,
		`SELECT name, uid FROM projects WHERE id = ?`,
		rec.ProjectID).Scan(&name, &uid)
	if err == nil {
		return name, uid, nil
	}
	if rec.ProjectName != "" && rec.ProjectUID != "" {
		return rec.ProjectName, rec.ProjectUID, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("project %d not imported before event %d: %w", rec.ProjectID, rec.ID, db.ErrNotFound)
	}
	return "", "", err
}

func importedProjectName(ctx context.Context, tx *sql.Tx, projectID int64, projectName string) (string, error) {
	var name string
	err := tx.QueryRowContext(ctx, `SELECT name FROM projects WHERE id = ?`, projectID).Scan(&name)
	if err == nil {
		return name, nil
	}
	if projectName != "" {
		return projectName, nil
	}
	return "", fmt.Errorf("project %d not imported before project snapshot: %w", projectID, err)
}

func wrapImportErr(kind string, err error) error {
	if err != nil {
		return fmt.Errorf("import %s: %w", kind, err)
	}
	return nil
}

func recordImportSchemaVersion(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO meta(key, value) VALUES('schema_version', ?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		strconv.Itoa(db.CurrentSchemaVersion()))
	if err != nil {
		return fmt.Errorf("record import schema version: %w", err)
	}
	return nil
}

func upsertSequence(ctx context.Context, tx *sql.Tx, name string, seq int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE sqlite_sequence SET seq = ? WHERE name = ?`, seq, name)
	if err != nil {
		return fmt.Errorf("update sqlite_sequence %s: %w", name, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite_sequence rows affected: %w", err)
	}
	if n == 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO sqlite_sequence(name, seq) VALUES(?, ?)`, name, seq); err != nil {
			return fmt.Errorf("insert sqlite_sequence %s: %w", name, err)
		}
	}
	return nil
}

func reconcileSequences(ctx context.Context, tx *sql.Tx) error {
	for _, table := range []string{"projects", "project_aliases", "issue_sync_bindings", "issues", "comments", "links", "import_mappings", "events", "purge_log", "project_purge_log", "api_tokens", "federation_enrollments", "federation_relay_outbox"} {
		var maxID int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(id), 0) FROM `+table).Scan(&maxID); err != nil {
			return fmt.Errorf("max id for %s: %w", table, err)
		}
		var stored sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			`SELECT MAX(seq) FROM sqlite_sequence WHERE name = ?`, table).Scan(&stored); err != nil {
			return fmt.Errorf("read sqlite_sequence %s: %w", table, err)
		}
		seq := maxID
		if stored.Valid && stored.Int64 > seq {
			seq = stored.Int64
		}
		if seq > 0 {
			if err := upsertSequence(ctx, tx, table, seq); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateBeforeCommit(ctx context.Context, tx *sql.Tx) error {
	if err := checkForeignKeyViolations(ctx, tx); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return fmt.Errorf("integrity_check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var msg string
		if err := rows.Scan(&msg); err != nil {
			return fmt.Errorf("integrity_check scan: %w", err)
		}
		if !strings.EqualFold(msg, "ok") {
			return fmt.Errorf("integrity_check: %s", msg)
		}
	}
	return rows.Err()
}

// checkForeignKeyViolations runs PRAGMA foreign_key_check, scans every
// returned row, resolves each violated FK to its column name, and returns a
// single error grouping per-row detail when at least one violation exists.
// Output is capped at 20 rows per child table to bound log size on widely-
// corrupted DBs.
func checkForeignKeyViolations(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("foreign_key_check: %w", err)
	}
	type viol struct {
		Table       string
		RowID       sql.NullInt64
		ParentTable string
		FKID        int
	}
	var all []viol
	for rows.Next() {
		var v viol
		if err := rows.Scan(&v.Table, &v.RowID, &v.ParentTable, &v.FKID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("foreign_key_check scan: %w", err)
		}
		all = append(all, v)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("foreign_key_check rows: %w", err)
	}
	// Close the foreign_key_check rows before the resolver loop: the resolver
	// issues PRAGMA queries on the same *sql.Tx, and SQLite requires the prior
	// result set closed before another statement runs on the connection.
	_ = rows.Close()
	if len(all) == 0 {
		return nil
	}
	resolver := NewFKColumnResolver(tx)
	var sb strings.Builder
	fmt.Fprintf(&sb, "foreign_key_check: %d violations:", len(all))
	truncated := false
	perTable := map[string]int{}
	for _, v := range all {
		if perTable[v.Table] >= 20 {
			truncated = true
			continue
		}
		perTable[v.Table]++
		col, resolveErr := resolver.Resolve(ctx, v.Table, v.FKID)
		if col == "" {
			col = "?"
		}
		rowidStr := "?"
		if v.RowID.Valid {
			rowidStr = fmt.Sprintf("%d", v.RowID.Int64)
		}
		fmt.Fprintf(&sb, "\n  %s rowid=%s parent=%s column=%s", v.Table, rowidStr, v.ParentTable, col)
		if resolveErr != nil {
			fmt.Fprintf(&sb, " (column resolver: %v)", resolveErr)
		}
	}
	if truncated {
		sb.WriteString("\n  (output capped at 20 rows per table)")
	}
	return errors.New(sb.String())
}

func relayExportEpoch(epoch int64) int64 {
	if epoch == 0 {
		return 1
	}
	return epoch
}
