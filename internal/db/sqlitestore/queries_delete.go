package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/kata/internal/db"
	katauid "go.kenn.io/kata/internal/uid"
)

// SoftDeleteIssue sets deleted_at on the issue and emits issue.soft_deleted,
// whose payload carries reason when it is non-empty.
// Already-deleted issues are returned as a no-op envelope (nil event,
// changed=false). Unknown issues return ErrNotFound.
func (d *Store) SoftDeleteIssue(ctx context.Context, issueID int64, actor, reason string) (db.Issue, *db.Event, bool, error) {
	return retryWrite3(ctx, d, func() (db.Issue, *db.Event, bool, error) {
		return d.softDeleteIssue(ctx, issueID, actor, reason)
	})
}

func (d *Store) softDeleteIssue(ctx context.Context, issueID int64, actor, reason string) (db.Issue, *db.Event, bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	issue, projectName, err := lookupIssueIncludingDeleted(ctx, tx, issueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := db.CheckProjectAccessTransaction(ctx, tx, issue.ProjectUID); err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := ensureProjectWritableTx(ctx, tx, issue.ProjectID); err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := publications.EnsureNoPending(ctx, tx, issue.ProjectID, issue.ID); err != nil {
		return db.Issue{}, nil, false, err
	}
	if issue.DeletedAt != nil {
		// Already soft-deleted; commit so the read-side state is consistent
		// (no-op tx is harmless) and return the no-op envelope.
		if err := tx.Commit(); err != nil {
			return db.Issue{}, nil, false, err
		}
		return issue, nil, false, nil
	}
	if err := rejectExternalRootContentMutationTx(ctx, tx, issue.ID, true); err != nil {
		return db.Issue{}, nil, false, err
	}
	// Conditional UPDATE — gated on deleted_at IS NULL — closes the
	// read-then-write race: a concurrent SoftDeleteIssue between our lookup
	// and our UPDATE would otherwise let both transactions emit events.
	deletedAt := time.Now().UTC().Format(sqliteTimeFormat)
	res, err := tx.ExecContext(ctx,
		`UPDATE issues
		 SET deleted_at = ?,
		     updated_at = ?
		 WHERE id = ? AND deleted_at IS NULL`, deletedAt, deletedAt, issueID)
	if err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("soft delete issue: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("soft delete rows affected: %w", err)
	}
	if n == 0 {
		// Lost the race — another tx soft-deleted this issue. No event.
		updated, err := issueByIDTx(ctx, tx, issueID)
		if err != nil {
			return db.Issue{}, nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return db.Issue{}, nil, false, err
		}
		return updated, nil, false, nil
	}
	payload, err := json.Marshal(struct {
		DeletedAt string `json:"deleted_at"`
		Reason    string `json:"reason,omitzero"`
	}{DeletedAt: deletedAt, Reason: reason})
	if err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("soft delete payload: %w", err)
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   issue.ProjectID,
		ProjectName: projectName,
		IssueID:     &issue.ID,
		Type:        "issue.soft_deleted",
		Actor:       actor,
		Payload:     string(payload),
	})
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	updated, err := issueByIDTx(ctx, tx, issueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return db.Issue{}, nil, false, err
	}
	return updated, &evt, true, nil
}

// RestoreIssue clears deleted_at and emits issue.restored. Not-deleted issues
// are returned as a no-op envelope. Unknown issues return ErrNotFound.
func (d *Store) RestoreIssue(ctx context.Context, issueID int64, actor string) (db.Issue, *db.Event, bool, error) {
	return retryWrite3(ctx, d, func() (db.Issue, *db.Event, bool, error) {
		return d.restoreIssue(ctx, issueID, actor)
	})
}

func (d *Store) restoreIssue(ctx context.Context, issueID int64, actor string) (db.Issue, *db.Event, bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	issue, projectName, err := lookupIssueIncludingDeleted(ctx, tx, issueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := db.CheckProjectAccessTransaction(ctx, tx, issue.ProjectUID); err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := ensureProjectWritableTx(ctx, tx, issue.ProjectID); err != nil {
		return db.Issue{}, nil, false, err
	}
	if issue.DeletedAt == nil {
		if err := tx.Commit(); err != nil {
			return db.Issue{}, nil, false, err
		}
		return issue, nil, false, nil
	}
	// Conditional UPDATE — gated on deleted_at IS NOT NULL — closes the
	// read-then-write race symmetric to SoftDeleteIssue.
	restoredAt := time.Now().UTC().Format(sqliteTimeFormat)
	res, err := tx.ExecContext(ctx,
		`UPDATE issues
		 SET deleted_at = NULL,
		     updated_at = ?
		 WHERE id = ? AND deleted_at IS NOT NULL`, restoredAt, issueID)
	if err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("restore issue: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("restore rows affected: %w", err)
	}
	if n == 0 {
		// Lost the race — another tx restored this issue. No event.
		updated, err := issueByIDTx(ctx, tx, issueID)
		if err != nil {
			return db.Issue{}, nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return db.Issue{}, nil, false, err
		}
		return updated, nil, false, nil
	}
	payload, err := json.Marshal(struct {
		RestoredAt string `json:"restored_at"`
		UpdatedAt  string `json:"updated_at"`
	}{RestoredAt: restoredAt, UpdatedAt: restoredAt})
	if err != nil {
		return db.Issue{}, nil, false, fmt.Errorf("restore payload: %w", err)
	}
	evt, err := d.insertEventTx(ctx, tx, eventInsert{
		ProjectID:   issue.ProjectID,
		ProjectName: projectName,
		IssueID:     &issue.ID,
		Type:        "issue.restored",
		Actor:       actor,
		Payload:     string(payload),
	})
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	updated, err := issueByIDTx(ctx, tx, issueID)
	if err != nil {
		return db.Issue{}, nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return db.Issue{}, nil, false, err
	}
	return updated, &evt, true, nil
}

// sqlReader is the subset of *sql.Conn / *sql.Tx used by helpers that need to
// run the same SELECT under either a connection-scoped manual transaction
// (BEGIN IMMEDIATE) or a database/sql-managed *sql.Tx.
type sqlReader interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// PurgeIssue runs the seven-step transaction from spec §3.5: cascade-deletes
// every dependent (events, comments, links, labels), reserves an SSE cursor by
// bumping sqlite_sequence above the deleted events' ids, writes a purge_log
// audit row, and finally removes the issues row (which fires the FTS deletion
// trigger). Uses BEGIN IMMEDIATE so the count snapshots in step 3 are stable
// against concurrent writers — no other writer can slip a comment/link/label
// in between counting and deleting.
//
// No issue.purged event is persisted; purge_log is the only audit record.
// Returns ErrNotFound if the issue does not exist (whether or not it had been
// soft-deleted first).
func (d *Store) PurgeIssue(ctx context.Context, issueID int64, actor string, reason *string) (db.PurgeLog, error) {
	return retryWrite1(ctx, d, func() (db.PurgeLog, error) {
		return d.purgeIssue(ctx, issueID, actor, reason)
	})
}

func (d *Store) purgeIssue(ctx context.Context, issueID int64, actor string, reason *string) (db.PurgeLog, error) {
	conn, err := d.Conn(ctx)
	if err != nil {
		return db.PurgeLog{}, fmt.Errorf("acquire conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if err := d.beginImmediateTransaction(ctx, conn); err != nil {
		return db.PurgeLog{}, fmt.Errorf("begin immediate: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			// Use a detached context so rollback runs even if the caller's
			// ctx is already canceled — otherwise the conn may return to the
			// pool with an open tx after a mid-flight cancellation.
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()

	issue, projectName, err := lookupIssueIncludingDeleted(ctx, conn, issueID)
	if err != nil {
		return db.PurgeLog{}, err
	}
	if err := publications.EnsureNoPending(ctx, conn, issue.ProjectID, issue.ID); err != nil {
		return db.PurgeLog{}, err
	}
	// The issue may have moved since the request resolved it; its current
	// project decides whether the caller may purge it.
	if err := db.CheckProjectAccessTransaction(ctx, conn, issue.ProjectUID); err != nil {
		return db.PurgeLog{}, err
	}
	if err := ensureFederatedSpokeUnsupportedTx(ctx, conn, issue.ProjectID); err != nil {
		return db.PurgeLog{}, err
	}
	if err := rejectActiveExternalRootIssuePurge(ctx, conn, issue.ID); err != nil {
		return db.PurgeLog{}, err
	}
	// A live peer's emitted manifest must remain downloadable. Permanent
	// deletion waits for its current namespace to drain; retired epochs and
	// explicitly revoked enrollments retain history without blocking cleanup.
	if err := rejectPendingRelayResetTx(ctx, conn, db.Project{ID: issue.ProjectID, UID: issue.ProjectUID}); err != nil {
		return db.PurgeLog{}, err
	}

	purgeLogID, err := purgeCascade(ctx, conn, issue, projectName, actor, reason, d.instanceUID)
	if err != nil {
		return db.PurgeLog{}, err
	}

	pl, err := scanPurgeLog(ctx, conn, purgeLogID)
	if err != nil {
		return db.PurgeLog{}, fmt.Errorf("re-fetch purge_log: %w", err)
	}
	if pl.PurgeResetAfterEventID != nil {
		pl.ResetProjectIDs, err = db.ProjectStreamResetProjectIDs(ctx, conn, pl.ProjectID, *pl.PurgeResetAfterEventID)
		if err != nil {
			return db.PurgeLog{}, fmt.Errorf("collect purge reset projects: %w", err)
		}
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return db.PurgeLog{}, fmt.Errorf("commit: %w", err)
	}
	committed = true
	return pl, nil
}

// connExec is the subset of *sql.Conn / *sql.Tx that purgeCascade needs:
// both reads and writes inside a manual transaction.
type connExec interface {
	sqlReader
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func rejectActiveExternalRootIssuePurge(ctx context.Context, q sqlReader, issueID int64) error {
	var active int
	err := q.QueryRowContext(ctx,
		`SELECT 1 FROM external_root_bindings WHERE issue_id = ? AND active = 1 LIMIT 1`,
		issueID,
	).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check active external root binding: %w", err)
	}
	return db.ErrExternalRootContentOwned
}

func rejectActiveExternalRootProjectPurge(ctx context.Context, q sqlReader, projectID int64) error {
	var active int
	err := q.QueryRowContext(ctx,
		`SELECT 1 FROM external_root_bindings WHERE project_id = ? AND active = 1 LIMIT 1`,
		projectID,
	).Scan(&active)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check active external root binding: %w", err)
	}
	return db.ErrExternalRootContentOwned
}

// purgeCascade is steps 2-7 of PurgeIssue. It runs inside the BEGIN IMMEDIATE
// transaction held by the caller and returns the purge_log row id of the audit
// row it inserted. Split out of PurgeIssue to keep the public method's body
// readable and to bound its cyclomatic complexity.
func purgeCascade(
	ctx context.Context,
	c projectPurgeQueryer,
	issue db.Issue,
	projectName string,
	actor string,
	reason *string,
	originInstanceUID string,
) (int64, error) {
	// Step 2: capture the events.id range about to be cascade-deleted so the
	// audit row records what the SSE reset cursor is reserving past. The
	// where clause matches per-link events (issue.linked / unlinked) via
	// issue_id / related_issue_id. Aggregated events from the PATCH path
	// (issue.links_changed) and root issue.created events on OTHER issues
	// that incidentally reference this issue in their payload are NOT
	// deleted: per Jesse's design call on kata#1, purging this issue must
	// not erase the historical context that another issue was once linked
	// to it. Mutation events that ARE about this issue (issue_id matches)
	// are still removed.
	eventsWhere, eventsArgs := purgeEventsCleanupWhere(issue)
	var eventCount int64
	var minEventID, maxEventID sql.NullInt64
	if err := c.QueryRowContext(ctx,
		`SELECT count(*), MIN(e.id), MAX(e.id) FROM events e WHERE `+eventsWhere,
		eventsArgs...).Scan(&eventCount, &minEventID, &maxEventID); err != nil {
		return 0, fmt.Errorf("scan event id range: %w", err)
	}

	// Step 3: count snapshots — stable under BEGIN IMMEDIATE.
	commentCount, err := scanCount(ctx, c,
		`SELECT count(*) FROM comments WHERE issue_id = ?`, issue.ID)
	if err != nil {
		return 0, fmt.Errorf("count comments: %w", err)
	}
	linkCount, err := scanCount(ctx, c,
		`SELECT count(*) FROM links WHERE from_issue_id = ? OR to_issue_id = ?`,
		issue.ID, issue.ID)
	if err != nil {
		return 0, fmt.Errorf("count links: %w", err)
	}
	labelCount, err := scanCount(ctx, c,
		`SELECT count(*) FROM issue_labels WHERE issue_id = ?`, issue.ID)
	if err != nil {
		return 0, fmt.Errorf("count labels: %w", err)
	}

	affectedProjects, err := db.PurgeResetProjects(ctx, c, issue)
	if err != nil {
		return 0, fmt.Errorf("collect affected federation streams: %w", err)
	}
	unlinkedProjects, err := db.PurgeUnlinkedProjects(ctx, c, issue.ProjectID, issue.ID)
	if err != nil {
		return 0, fmt.Errorf("collect unlinked projects: %w", err)
	}

	// Step 4: cascade-delete dependents. Order is bounded by foreign keys —
	// events (which can reference issues via issue_id/related_issue_id) and
	// the relationship rows (comments, links, labels) all reference issues, so
	// they must go before the issues row in step 7. Mutual ordering between
	// the four below is otherwise free.
	if _, err := c.ExecContext(ctx,
		`DELETE FROM events AS e WHERE `+eventsWhere, eventsArgs...); err != nil {
		return 0, fmt.Errorf("delete events: %w", err)
	}
	// Detach surviving aggregated issue.links_changed events from the
	// purged issue by clearing only the local FK. The UID is part of the
	// immutable event envelope and may also be covered by a retained root
	// receipt, so preserve it as historical evidence.
	if _, err := c.ExecContext(ctx,
		`UPDATE events
		    SET related_issue_id = NULL
		  WHERE related_issue_id = ? AND type = 'issue.links_changed'`,
		issue.ID); err != nil {
		return 0, fmt.Errorf("detach aggregated event peer refs: %w", err)
	}
	// A source reply keeps its original event, payload and portable target UID.
	// Only the local FK is detached, so the event's content hash is unchanged.
	if _, err := c.ExecContext(ctx,
		`UPDATE events SET related_issue_id = NULL WHERE related_issue_id = ? AND type = 'issue.commented'`, issue.ID); err != nil {
		return 0, fmt.Errorf("detach reply target issue: %w", err)
	}
	// Signed receipts stay: their per-project sequence is a relay cursor, and
	// removing one would let the next receipt reuse a delivered sequence.
	if _, err := c.ExecContext(ctx, `DELETE FROM federation_entity_provenance
		 WHERE project_uid = ? AND ((kind = 'issue' AND entity_uid = ?)
		    OR (kind = 'comment' AND entity_uid IN (SELECT uid FROM comments WHERE issue_id = ?)))`,
		issue.ProjectUID, issue.UID, issue.ID); err != nil {
		return 0, fmt.Errorf("delete entity attribution: %w", err)
	}
	if err := deleteIssuePendingCreationTx(ctx, c, issue); err != nil {
		return 0, fmt.Errorf("delete pending creation intent: %w", err)
	}
	if _, err := c.ExecContext(ctx,
		`DELETE FROM comments WHERE issue_id = ?`, issue.ID); err != nil {
		return 0, fmt.Errorf("delete comments: %w", err)
	}
	if _, err := c.ExecContext(ctx,
		`DELETE FROM links WHERE from_issue_id = ? OR to_issue_id = ?`,
		issue.ID, issue.ID); err != nil {
		return 0, fmt.Errorf("delete links: %w", err)
	}
	if _, err := c.ExecContext(ctx,
		`DELETE FROM issue_labels WHERE issue_id = ?`, issue.ID); err != nil {
		return 0, fmt.Errorf("delete labels: %w", err)
	}
	if _, err := c.ExecContext(ctx,
		`DELETE FROM pending_claim_requests WHERE issue_id = ?`, issue.ID); err != nil {
		return 0, fmt.Errorf("delete pending claim requests: %w", err)
	}
	if _, err := c.ExecContext(ctx,
		`DELETE FROM issue_claims WHERE issue_id = ?`, issue.ID); err != nil {
		return 0, fmt.Errorf("delete issue claims: %w", err)
	}
	if err := db.DeletePrivateIssueMark(ctx, c, issue.UID); err != nil {
		return 0, err
	}
	if issue.RecurrenceID != nil {
		if _, err := c.ExecContext(ctx, `UPDATE recurrences
			   SET last_materialized_uid = (
			         SELECT uid FROM issues
			          WHERE recurrence_id = ? AND id <> ? AND occurrence_key IS NOT NULL
			          ORDER BY occurrence_key DESC, id DESC LIMIT 1
			       ),
			       revision = revision + 1,
			       updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
			 WHERE id = ? AND last_materialized_uid = ?`,
			*issue.RecurrenceID, issue.ID, *issue.RecurrenceID, issue.UID); err != nil {
			return 0, fmt.Errorf("repair recurrence materialization cursor: %w", err)
		}
	}

	// Step 5: every successful issue purge changes snapshot-visible state, including
	// imported comments whose source events are absent. Reserve a reset cursor
	// unconditionally so clients cannot reuse a snapshot that still contains it.
	reservedCursor, err := reserveEventSequence(ctx, c, true)
	if err != nil {
		return 0, err
	}

	if err := db.RecordProjectStreamResets(ctx, c, affectedProjects, reservedCursor.Int64); err != nil {
		return 0, fmt.Errorf("invalidate former federation streams: %w", err)
	}
	if err := db.RecordProjectUnlinkResets(ctx, c, unlinkedProjects, reservedCursor.Int64); err != nil {
		return 0, fmt.Errorf("invalidate unlinked projects: %w", err)
	}

	purgeUID, err := katauid.New()
	if err != nil {
		return 0, fmt.Errorf("generate purge uid: %w", err)
	}
	// Step 6: write the audit row. sql.NullInt64 carries through as either
	// INTEGER or NULL; database/sql handles the marshaling. short_id is
	// snapshotted so assignShortIDIn can tombstone the slot against future
	// creates whose ULID suffix would otherwise collide.
	res, err := c.ExecContext(ctx,
		`INSERT INTO purge_log(
		   uid, origin_instance_uid,
		   project_id, purged_issue_id, issue_uid, project_uid, project_name,
		   short_id, issue_title, issue_author, comment_count, link_count, label_count,
		   event_count, events_deleted_min_id, events_deleted_max_id,
		   purge_reset_after_event_id, actor, reason)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		purgeUID, originInstanceUID,
		issue.ProjectID, issue.ID, issue.UID, issue.ProjectUID, projectName,
		issue.ShortID, issue.Title, issue.Author, commentCount, linkCount, labelCount,
		eventCount, minEventID, maxEventID, reservedCursor, actor, reason)
	if err != nil {
		return 0, fmt.Errorf("insert purge_log: %w", err)
	}
	purgeLogID, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("purge_log last id: %w", err)
	}

	// Portable vectors are issue data even when their input is stale.
	if _, err := c.ExecContext(ctx, `DELETE FROM federation_embedding_artifacts WHERE issue_uid=?`, issue.UID); err != nil {
		return 0, fmt.Errorf("delete embedding artifacts: %w", err)
	}

	// Step 7: remove the issues row. The issues_ad_fts trigger fires here and
	// drops the matching FTS row.
	if _, err := c.ExecContext(ctx,
		`DELETE FROM issues WHERE id = ?`, issue.ID); err != nil {
		return 0, fmt.Errorf("delete issue: %w", err)
	}
	return purgeLogID, nil
}

// scanCount runs a `SELECT count(*) ...` statement and returns the result.
func scanCount(ctx context.Context, r sqlReader, query string, args ...any) (int64, error) {
	var n int64
	if err := r.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// reserveEventSequence advances sqlite_sequence for events past the current
// seq, returning the reserved value as a NullInt64 (Valid=true) for the
// purge_log row's purge_reset_after_event_id column. It creates the sequence
// row when no event has ever been inserted. If needsReset is false, it returns
// NullInt64{} so the column stores NULL (no SSE reset needed).
func reserveEventSequence(ctx context.Context, c connExec, needsReset bool) (sql.NullInt64, error) {
	if !needsReset {
		return sql.NullInt64{}, nil
	}
	var seq int64
	if err := c.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM sqlite_sequence WHERE name = 'events'`).Scan(&seq); err != nil {
		return sql.NullInt64{}, fmt.Errorf("read events seq: %w", err)
	}
	seq++
	res, err := c.ExecContext(ctx,
		`UPDATE sqlite_sequence SET seq = ? WHERE name = 'events'`, seq)
	if err != nil {
		return sql.NullInt64{}, fmt.Errorf("bump events seq: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return sql.NullInt64{}, fmt.Errorf("count updated events seq: %w", err)
	}
	if rows == 0 {
		if _, err := c.ExecContext(ctx,
			`INSERT INTO sqlite_sequence(name, seq) VALUES('events', ?)`, seq); err != nil {
			return sql.NullInt64{}, fmt.Errorf("create events seq: %w", err)
		}
	}
	return sql.NullInt64{Int64: seq, Valid: true}, nil
}

// scanPurgeLog re-reads the purge_log row inserted by purgeCascade so the
// caller receives a typed PurgeLog with nullable fields decoded as *int64.
// Returns ErrNotFound when no row matches; callers in PurgeIssue see this only
// if the just-inserted row is missing (which would indicate a DB-level bug).
func scanPurgeLog(ctx context.Context, r sqlReader, id int64) (db.PurgeLog, error) {
	const q = `
		SELECT id, uid, origin_instance_uid, project_id, purged_issue_id, issue_uid, project_uid,
		       project_name, short_id, issue_title, issue_author, comment_count, link_count, label_count,
		       event_count, events_deleted_min_id, events_deleted_max_id,
		       purge_reset_after_event_id, actor, reason, purged_at
		FROM purge_log WHERE id = ?`
	var pl db.PurgeLog
	err := r.QueryRowContext(ctx, q, id).Scan(
		&pl.ID, &pl.UID, &pl.OriginInstanceUID, &pl.ProjectID, &pl.PurgedIssueID, &pl.IssueUID,
		&pl.ProjectUID, &pl.ProjectName, &pl.ShortID, &pl.IssueTitle, &pl.IssueAuthor, &pl.CommentCount,
		&pl.LinkCount, &pl.LabelCount, &pl.EventCount,
		&pl.EventsDeletedMinID, &pl.EventsDeletedMaxID,
		&pl.PurgeResetAfterEventID, &pl.Actor, &pl.Reason, &pl.PurgedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return db.PurgeLog{}, db.ErrNotFound
	}
	if err != nil {
		return db.PurgeLog{}, fmt.Errorf("scan purge_log: %w", err)
	}
	return pl, nil
}

// lookupIssueIncludingDeleted fetches an issue + its project's name for
// event snapshotting. Unlike lookupIssueForEvent (queries.go), this version
// does NOT filter out soft-deleted rows — it's the right primitive for the
// destructive ladder verbs that need to operate on deleted issues. Each verb
// applies its own federation gate.
func lookupIssueIncludingDeleted(ctx context.Context, r sqlReader, issueID int64) (db.Issue, string, error) {
	const q = `SELECT ` + issueColumns + `, p.name
		FROM issues i
		JOIN projects p ON p.id = i.project_id
		WHERE i.id = ?`
	var (
		i           db.Issue
		projectName string
	)
	err := r.QueryRowContext(ctx, q, issueID).
		Scan(&i.ID, &i.UID, &i.ProjectID, &i.ProjectUID, &i.ShortID, &i.Title, &i.Body, &i.Status,
			&i.ClosedReason, &i.Owner, &i.AssignmentExpiresOn, &i.Priority, &i.Author,
			&i.Metadata, &i.Revision, &i.ContentRevision,
			&i.RecurrenceID, &i.OccurrenceKey,
			&i.CreatedAt, &i.UpdatedAt, &i.ClosedAt, &i.DeletedAt, &i.AttributionView, &projectName)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Issue{}, "", db.ErrNotFound
	}
	if err != nil {
		return db.Issue{}, "", fmt.Errorf("lookup issue including deleted: %w", err)
	}
	handle, _ := db.IssueTeammate(i.Metadata)
	i.SourceFallback(i.Author, handle)
	db.RecordExposedIssue(ctx, i.ID)
	return i, projectName, nil
}

// purgeEventsCleanupWhere returns the SQL fragment + bound args that match
// every event the issue's purge should delete: events whose issue_id IS
// this issue, plus per-link events (issue.linked / issue.unlinked) whose
// related_issue_id pointed at this issue.
//
// Reply issue.commented events retain their source history and portable target.
// Aggregated issue.links_changed events are also excluded from the
// related_issue_id delete path even though iteration-16 sets
// related_issue_id for single-peer edits. Without that exclusion a
// `kata edit subject --blocks target` would lose subject's link history
// when target is purged, while the same edit batched with a second peer
// (multi-peer → NULL related_issue_id) would survive — a batch-size-
// dependent inconsistency. Per Jesse's design call on kata#1, purging
// an issue must not erase the historical context that another issue
// was once linked to it; payload-only references and single-peer
// envelope references are equally protected.
//
// Other-issue events that merely reference this issue in their payload
// (issue.created with an initial-link to this issue, issue.links_changed
// with this issue in a *_uids slice) are likewise PRESERVED.
func purgeEventsCleanupWhere(issue db.Issue) (string, []any) {
	// Keep all four branches at the top level of the OR so SQLite can use
	// MULTI-INDEX OR over the existing single-column event indexes.
	clause := `(e.issue_id = ? OR e.issue_uid = ? OR (e.related_issue_id = ? AND e.type NOT IN ('issue.links_changed', 'issue.commented')) OR (e.related_issue_uid = ? AND e.type NOT IN ('issue.links_changed', 'issue.commented')))`
	args := []any{issue.ID, issue.UID, issue.ID, issue.UID}
	return clause, args
}
