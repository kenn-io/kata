package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
)

// MaxEventID returns the highest events.id, or 0 when the table is empty. The
// SSE handler uses this as the high-water mark snapshot after Subscribe.
func (d *Store) MaxEventID(ctx context.Context) (int64, error) {
	var n sql.NullInt64
	err := d.QueryRowContext(ctx, `SELECT MAX(id) FROM events`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("max event id: %w", err)
	}
	if !n.Valid {
		return 0, nil
	}
	return n.Int64, nil
}

// EventsAfter returns up to Limit events ordered by id ASC. The issue and
// related_issue short_ids are joined from the live `issues` table so events
// render with display ids that stay current even after `kata projects merge`
// or a future federation merge shifts a peer's short_id. UIDs remain stable.
// The joins match by row id / UID alone — both globally unique — with no
// project filter: a link event's related issue may live in another project,
// and `kata move` rehomes an issue while its historical events stay put.
func (d *Store) EventsAfter(ctx context.Context, p db.EventsAfterParams) ([]db.Event, error) {
	q, args := eventsAfterQuery(ctx, p)
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("events after: %w", err)
	}
	var events []db.Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan event: %w", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// Keep empty event pages non-nil, matching the PostgreSQL store and making
	// callers safe to consume without nil-slice special cases.
	out := make([]db.Event, 0, len(events))
	lookup := eventIssueLookup(ctx, d)
	for _, e := range events {
		reset, err := lookup.RequiresProjectScopeReset(ctx, e)
		if err != nil {
			return nil, fmt.Errorf("check event project scope: %w", err)
		}
		if reset {
			if sourceUID := db.EventDepartureProjectUID(ctx, e); sourceUID != "" {
				project, projectErr := d.ProjectByUID(ctx, sourceUID)
				if errors.Is(projectErr, db.ErrNotFound) {
					e = db.ProjectScopeResetCursor(e)
				} else if projectErr != nil {
					return nil, fmt.Errorf("resolve moved issue source project: %w", projectErr)
				} else {
					e = db.ProjectScopeResetEventInProject(e, project)
				}
			} else {
				e = db.ProjectScopeResetEvent(e)
			}
		}
		out = append(out, e)
	}
	return out, nil
}

const maxPrefixIndexRanges = 16

func eventsAfterQuery(ctx context.Context, p db.EventsAfterParams) (string, []any) {
	if p.ProjectID != 0 && p.IssueUID == "" && !p.StatusHistory {
		if len(p.Types) == 0 && p.TypeFilter.Active() && len(p.TypeFilter.Prefixes) > 0 && p.TypeFilter.Valid() {
			ranges := p.TypeFilter.NormalizedPrefixRanges()
			if len(ranges) <= maxPrefixIndexRanges {
				return eventsAfterProjectTypePrefixQuery(ctx, p, ranges)
			}
		}
		if len(p.Types) > 0 && !p.TypeFilter.Active() {
			uniqueTypes := dedupeEventTypes(p.Types)
			if len(uniqueTypes) <= maxPrefixIndexRanges {
				return eventsAfterProjectExactTypesQuery(ctx, p, uniqueTypes)
			}
		}
	}
	conds := []string{"e.id > ?", "p.name <> ?"}
	args := []any{p.AfterID, db.SystemProjectName}
	conds = append(conds, authorizedEventStreamPredicate(ctx, &args))
	if p.ThroughID != 0 {
		conds = append(conds, "e.id <= ?")
		args = append(args, p.ThroughID)
	}
	conds, args = eventSubjectAndTypeFilters(conds, args, p.IssueUID, p.Types)
	if p.StatusHistory {
		conds = append(conds, db.StatusHistoryPredicate(func(key string) string {
			return "json_type(e.payload, '$." + key + "') IS NOT NULL"
		}))
	}
	if p.TypeFilter.Active() {
		conds = append(conds, p.TypeFilter.Predicate(func(prefixes []string) string {
			encoded, _ := json.Marshal(prefixes)
			args = append(args, string(encoded))
			return "EXISTS (SELECT 1 FROM json_each(?) AS prefix WHERE instr(e.type, prefix.value) = 1)"
		}))
	}
	where := strings.Join(conds, " AND ")
	selectEvents := eventSelect
	if p.StatusHistory {
		// SQLite otherwise prefers idx_events_issue_uid, which reads every event
		// of the issue.
		selectEvents = strings.Replace(eventSelect, "FROM events e", "FROM events e INDEXED BY idx_events_issue_status", 1)
	}
	var q string
	if p.ProjectID != 0 {
		if !db.EventQueryIncludesDepartures(p) {
			q = selectEvents + " WHERE " + where + " AND e.project_id = ? ORDER BY e.id ASC LIMIT ?"
			args = append(args, p.ProjectID)
		} else {
			sharedArgs := args
			q = selectEvents + " WHERE " + where + " AND e.project_id = ?"
			args = append(args, p.ProjectID)
			// Keep the moved-from expression searchable through idx_events_moved_from_id.
			// Read the UID in this snapshot; unary + removes its column affinity so
			// SQLite can seek the expression index even before ANALYZE.
			// An inner ORDER BY/LIMIT on this leg can select a rowid walk after ANALYZE.
			q += " UNION ALL " + selectEvents + " WHERE " + where + `
 AND e.type='issue.moved'
 AND json_extract(e.payload,'$.from_project_uid') = (SELECT +uid FROM projects WHERE id = ?)
 AND e.project_id <> ? ORDER BY 1 LIMIT ?`
			args = append(args, sharedArgs...)
			args = append(args, p.ProjectID, p.ProjectID)
		}
	} else {
		q = selectEvents + " WHERE " + where + " ORDER BY e.id ASC LIMIT ?"
	}
	return q, append(args, p.Limit)
}

func dedupeEventTypes(types []string) []string {
	out := make([]string, 0, len(types))
	for _, t := range types {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

func eventsAfterProjectExactTypesQuery(ctx context.Context, p db.EventsAfterParams, types []string) (string, []any) {
	var (
		legs []string
		args []any
	)
	for _, eventType := range types {
		conds := []string{"e.project_id = ?", "e.type = ?", "e.id > ?", "p.name <> ?"}
		args = append(args, p.ProjectID, eventType, p.AfterID, db.SystemProjectName)
		if p.ThroughID != 0 {
			conds = append(conds, "e.id <= ?")
			args = append(args, p.ThroughID)
		}
		conds = append(conds, authorizedEventStreamPredicate(ctx, &args))
		args = append(args, p.Limit)
		legs = append(legs, `SELECT id FROM (SELECT e.id FROM events e INDEXED BY idx_events_project_type_id JOIN projects p ON p.id = e.project_id WHERE `+
			strings.Join(conds, " AND ")+` ORDER BY e.id ASC LIMIT ?)`)
	}
	if db.EventQueryIncludesDepartures(p) {
		legs, args = appendProjectDepartureIDLeg(ctx, p, legs, args)
	}
	return wrapProjectEventIDLegs(legs, args, p.Limit)
}

func eventsAfterProjectTypePrefixQuery(ctx context.Context, p db.EventsAfterParams, ranges []db.PrefixRange) (string, []any) {
	var (
		legs []string
		args []any
	)
	var excludeJSON string
	if len(p.TypeFilter.ExcludePrefixes) > 0 {
		encoded, _ := json.Marshal(p.TypeFilter.ExcludePrefixes)
		excludeJSON = string(encoded)
	}

	addExactLeg := func(eventType string) {
		conds := []string{"e.project_id = ?", "e.type = ?", "e.id > ?", "p.name <> ?"}
		args = append(args, p.ProjectID, eventType, p.AfterID, db.SystemProjectName)
		if p.ThroughID != 0 {
			conds = append(conds, "e.id <= ?")
			args = append(args, p.ThroughID)
		}
		conds = append(conds, authorizedEventStreamPredicate(ctx, &args))
		args = append(args, p.Limit)
		legs = append(legs, `SELECT id FROM (SELECT e.id FROM events e INDEXED BY idx_events_project_type_id JOIN projects p ON p.id = e.project_id WHERE `+
			strings.Join(conds, " AND ")+` ORDER BY e.id ASC LIMIT ?)`)
	}

	addExactLeg(db.ProjectScopeResetEventType)
	for _, r := range ranges {
		if r.Lower != db.ProjectScopeResetEventType && p.TypeFilter.Matches(r.Lower) {
			addExactLeg(r.Lower)
		}
		conds := []string{"e.project_id = ?", "e.type > ?"}
		args = append(args, p.ProjectID, r.Lower)
		if r.HasUpper {
			conds = append(conds, "e.type < ?")
			args = append(args, r.Upper)
		}
		if strings.HasPrefix(db.ProjectScopeResetEventType, r.Lower) && r.Lower != db.ProjectScopeResetEventType {
			conds = append(conds, "e.type <> ?")
			args = append(args, db.ProjectScopeResetEventType)
		}
		conds = append(conds, "e.id > ?", "p.name <> ?")
		args = append(args, p.AfterID, db.SystemProjectName)
		if p.ThroughID != 0 {
			conds = append(conds, "e.id <= ?")
			args = append(args, p.ThroughID)
		}
		if excludeJSON != "" {
			conds = append(conds, "NOT EXISTS (SELECT 1 FROM json_each(?) AS prefix WHERE instr(e.type, prefix.value) = 1)")
			args = append(args, excludeJSON)
		}
		conds = append(conds, authorizedEventStreamPredicate(ctx, &args))
		// Pin idx_events_project_type_id so MERGE (UNION ALL) does not walk
		// idx_events_project across the entire project history to avoid sorting.
		legs = append(legs, `SELECT e.id FROM events e INDEXED BY idx_events_project_type_id JOIN projects p ON p.id = e.project_id WHERE `+strings.Join(conds, " AND "))
	}

	if db.EventQueryIncludesDepartures(p) {
		legs, args = appendProjectDepartureIDLeg(ctx, p, legs, args)
	}
	return wrapProjectEventIDLegs(legs, args, p.Limit)
}

func appendProjectDepartureIDLeg(ctx context.Context, p db.EventsAfterParams, legs []string, args []any) ([]string, []any) {
	conds := []string{
		"e.type = 'issue.moved'",
		"json_extract(e.payload,'$.from_project_uid') = (SELECT +uid FROM projects WHERE id = ?)",
		"e.project_id <> ?",
		"e.id > ?",
		"p.name <> ?",
	}
	args = append(args, p.ProjectID, p.ProjectID, p.AfterID, db.SystemProjectName)
	if p.ThroughID != 0 {
		conds = append(conds, "e.id <= ?")
		args = append(args, p.ThroughID)
	}
	conds = append(conds, authorizedEventStreamPredicate(ctx, &args))
	legs = append(legs, `SELECT e.id FROM events e JOIN projects p ON p.id = e.project_id WHERE `+strings.Join(conds, " AND "))
	return legs, args
}

func wrapProjectEventIDLegs(legs []string, args []any, limit int) (string, []any) {
	args = append(args, limit)
	q := `WITH matched(id) AS (` + strings.Join(legs, " UNION ALL ") + `),
top_ids(id) AS (SELECT id FROM matched ORDER BY id ASC LIMIT ?)
SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, p.uid, e.project_name,
       e.issue_id, e.issue_uid, i.short_id, e.related_issue_id, e.related_issue_uid, ri.short_id,
       e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.content_hash, e.created_at
  FROM top_ids t
  JOIN events e ON e.id = t.id
  JOIN projects p ON p.id = e.project_id
  LEFT JOIN issues i ON i.id = e.issue_id OR (e.issue_id IS NULL AND e.issue_uid IS NOT NULL AND i.uid = e.issue_uid)
  LEFT JOIN issues ri ON ri.id = e.related_issue_id OR (e.related_issue_id IS NULL AND e.related_issue_uid IS NOT NULL AND ri.uid = e.related_issue_uid)
 ORDER BY e.id ASC`
	return q, args
}

func eventsAfterTx(ctx context.Context, tx *sql.Tx, afterID int64) ([]db.Event, error) {
	rows, err := tx.QueryContext(ctx, `SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, p.uid, e.project_name,
             e.issue_id, e.issue_uid, i.short_id, e.related_issue_id, e.related_issue_uid, ri.short_id,
             e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.content_hash, e.created_at
        FROM events e
        JOIN projects p ON p.id = e.project_id
        LEFT JOIN issues i ON i.id = e.issue_id OR (e.issue_id IS NULL AND e.issue_uid IS NOT NULL AND i.uid = e.issue_uid)
        LEFT JOIN issues ri ON ri.id = e.related_issue_id OR (e.related_issue_id IS NULL AND e.related_issue_uid IS NOT NULL AND ri.uid = e.related_issue_uid)
       WHERE e.id > ? ORDER BY e.id ASC`, afterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []db.Event
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}

// EventsByUIDs returns project events matching uids in insertion order. It is
// used by federation ingest to broadcast only fresh rows after an all-or-
// nothing insert commits.
func (d *Store) EventsByUIDs(ctx context.Context, projectID int64, uids []string) ([]db.Event, error) {
	return eventsByUIDs(ctx, d, projectID, uids)
}

func eventsByUIDs(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectID int64, uids []string) ([]db.Event, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	found := make(map[string]db.Event, len(uids))
	for chunk := range slices.Chunk(uids, eventsByUIDsChunk) {
		args := make([]any, 0, len(chunk)+1)
		args = append(args, projectID)
		for _, uid := range chunk {
			args = append(args, uid)
		}
		query := eventSelect + ` WHERE e.project_id = ? AND e.uid IN (?` + strings.Repeat(",?", len(chunk)-1) + `)`
		if err := scanEventsByUID(ctx, q, query, args, found); err != nil {
			return nil, err
		}
	}
	out := make([]db.Event, 0, len(uids))
	for _, uid := range uids {
		event, ok := found[uid]
		if !ok {
			return nil, db.ErrNotFound
		}
		out = append(out, event)
	}
	return out, nil
}

// eventsByUIDsAnyProject resolves stored event UIDs across project boundaries.
// Pulled pages for a destination project can carry foreign-project envelopes
// stored under their source project ID.
func eventsByUIDsAnyProject(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, uids []string) ([]db.Event, error) {
	if len(uids) == 0 {
		return nil, nil
	}
	found := make(map[string]db.Event, len(uids))
	for chunk := range slices.Chunk(uids, eventsByUIDsChunk) {
		args := make([]any, 0, len(chunk))
		for _, uid := range chunk {
			args = append(args, uid)
		}
		//nolint:gosec // Only generated ? placeholders enter SQL; UIDs are bound.
		query := eventSelect + ` WHERE e.uid IN (?` + strings.Repeat(",?", len(chunk)-1) + `)`
		if err := scanEventsByUID(ctx, q, query, args, found); err != nil {
			return nil, err
		}
	}
	out := make([]db.Event, 0, len(uids))
	for _, uid := range uids {
		event, ok := found[uid]
		if !ok {
			return nil, db.ErrNotFound
		}
		out = append(out, event)
	}
	return out, nil
}

// eventsByUIDsChunk keeps each IN list well below SQLite's bound-parameter limit.
const eventsByUIDsChunk = 500

func scanEventsByUID(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, query string, args []any, found map[string]db.Event) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read events by uid: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return fmt.Errorf("read events by uid: %w", err)
		}
		found[event.UID] = event
	}
	return rows.Err()
}

// EventsInWindow returns every event in the requested window. There is no row
// cap: digest is a one-shot read and the caller has already chosen a finite
// window. Callers are expected to pass a sane window (typically <= 7 days).
func (d *Store) EventsInWindow(ctx context.Context, p db.EventsInWindowParams) ([]db.Event, error) {
	var (
		conds []string
		args  []any
	)
	conds = append(conds, "e.created_at >= ?")
	args = append(args, p.Since)
	conds = append(conds, "e.created_at <= ?")
	args = append(args, p.Until)
	conds = append(conds, "p.name <> ?")
	args = append(args, db.SystemProjectName)
	conds = append(conds, authorizedEventPredicate(ctx, &args))
	if p.ProjectID != 0 {
		conds = append(conds, "e.project_id = ?")
		args = append(args, p.ProjectID)
	}
	conds, args = eventSubjectAndTypeFilters(conds, args, p.IssueUID, p.Types)
	if len(p.Actors) > 0 {
		placeholders := make([]string, len(p.Actors))
		for i, a := range p.Actors {
			placeholders[i] = "?"
			args = append(args, a)
		}
		conds = append(conds, "e.actor IN ("+strings.Join(placeholders, ",")+")")
	}
	q := `SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, p.uid, e.project_name, e.issue_id, e.issue_uid, i.short_id,
	             e.related_issue_id, e.related_issue_uid, ri.short_id,
	             e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.content_hash, e.created_at
	      FROM events e
	      JOIN projects p ON p.id = e.project_id
	      LEFT JOIN issues i ON i.id = e.issue_id OR (e.issue_id IS NULL AND e.issue_uid IS NOT NULL AND i.uid = e.issue_uid)
	      LEFT JOIN issues ri ON ri.id = e.related_issue_id OR (e.related_issue_id IS NULL AND e.related_issue_uid IS NOT NULL AND ri.uid = e.related_issue_uid)
	      WHERE ` + strings.Join(conds, " AND ") + ` ORDER BY e.id ASC`
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("events in window: %w", err)
	}
	var events []db.Event
	for rows.Next() {
		var e db.Event
		if err := rows.Scan(&e.ID, &e.UID, &e.OriginInstanceUID, &e.ProjectID, &e.ProjectUID, &e.ProjectName, &e.IssueID, &e.IssueUID, &e.IssueShortID,
			&e.RelatedIssueID, &e.RelatedIssueUID, &e.RelatedIssueShortID,
			&e.Type, &e.Actor, &e.Payload, &e.HLCPhysicalMS, &e.HLCCounter, &e.ContentHash, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var out []db.Event
	lookup := eventIssueLookup(ctx, d)
	for _, event := range events {
		reset, err := lookup.RequiresProjectScopeReset(ctx, event)
		if err != nil {
			return nil, fmt.Errorf("check event project scope: %w", err)
		}
		if reset {
			continue
		}
		out = append(out, event)
	}
	return out, nil
}

// DigestInWindow folds events in the inclusive timestamp window into digest
// totals and per-actor issue summaries without buffering full event payloads.
func (d *Store) DigestInWindow(ctx context.Context, p db.EventsInWindowParams) (db.DigestResult, error) {
	if _, restricted := db.AuthorizedProjects(ctx); restricted {
		return digestInWindowFallback(ctx, d, p)
	}
	trackExposed := db.HasExposedIssues(ctx)
	q, args := digestInWindowQuery(p, trackExposed)
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return db.DigestResult{}, fmt.Errorf("digest in window: %w", err)
	}
	var pendingUIDs map[string]struct{}
	builder := db.NewDigestBuilder()
	for rows.Next() {
		var (
			row          db.DigestRow
			issueUID     sql.NullString
			issueShortID sql.NullString
			detail       sql.NullString
		)
		if trackExposed {
			var (
				subjectID  sql.NullInt64
				relatedID  sql.NullInt64
				relatedUID sql.NullString
			)
			if err := rows.Scan(
				&row.ProjectID, &row.ProjectName, &issueUID, &issueShortID,
				&row.Type, &row.Actor, &detail,
				&subjectID, &relatedID, &relatedUID,
			); err != nil {
				_ = rows.Close()
				return db.DigestResult{}, fmt.Errorf("scan digest row: %w", err)
			}
			if subjectID.Valid {
				db.RecordExposedIssue(ctx, subjectID.Int64)
			}
			if relatedID.Valid {
				db.RecordExposedIssue(ctx, relatedID.Int64)
			} else if relatedUID.Valid && relatedUID.String != "" {
				if pendingUIDs == nil {
					pendingUIDs = map[string]struct{}{}
				}
				pendingUIDs[relatedUID.String] = struct{}{}
			}
		} else {
			if err := rows.Scan(
				&row.ProjectID, &row.ProjectName, &issueUID, &issueShortID,
				&row.Type, &row.Actor, &detail,
			); err != nil {
				_ = rows.Close()
				return db.DigestResult{}, fmt.Errorf("scan digest row: %w", err)
			}
		}
		row.IssueUID = issueUID.String
		row.IssueShortID = issueShortID.String
		row.Detail = detail.String
		builder.AddRow(row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return db.DigestResult{}, err
	}
	if err := rows.Close(); err != nil {
		return db.DigestResult{}, err
	}
	if len(pendingUIDs) > 0 {
		lookup := eventIssueLookup(ctx, d)
		for uid := range pendingUIDs {
			issue, err := lookup.IssueByUID(uid)
			if errors.Is(err, db.ErrNotFound) {
				continue
			}
			if err != nil {
				return db.DigestResult{}, fmt.Errorf("resolving digest event issue %s: %w", uid, err)
			}
			db.RecordExposedIssue(ctx, issue.ID)
		}
	}
	return builder.Build(), nil
}

func digestInWindowQuery(p db.EventsInWindowParams, trackExposed bool) (string, []any) {
	var (
		conds []string
		args  []any
	)
	conds = append(conds, "e.created_at >= ?")
	args = append(args, p.Since)
	conds = append(conds, "e.created_at <= ?")
	args = append(args, p.Until)
	conds = append(conds, "p.name <> ?")
	args = append(args, db.SystemProjectName)
	if p.ProjectID != 0 {
		conds = append(conds, "e.project_id = ?")
		args = append(args, p.ProjectID)
	}
	conds, args = eventSubjectAndTypeFilters(conds, args, p.IssueUID, p.Types)
	if len(p.Actors) > 0 {
		placeholders := make([]string, len(p.Actors))
		for i, a := range p.Actors {
			placeholders[i] = "?"
			args = append(args, a)
		}
		conds = append(conds, "e.actor IN ("+strings.Join(placeholders, ",")+")")
	}
	exposedCols := ""
	if trackExposed {
		exposedCols = ", COALESCE(e.issue_id, iu.id), e.related_issue_id, e.related_issue_uid"
	}
	q := `SELECT e.project_id, p.name, e.issue_uid, COALESCE(i.short_id, iu.short_id),
	             e.type, e.actor,
	             CASE
	               WHEN e.type = 'issue.links_changed' THEN e.payload
	               WHEN e.type IN ('issue.created','issue.closed','issue.assigned','issue.assignment_renewed','issue.priority_set','issue.labeled','issue.unlabeled','issue.linked','issue.unlinked')
	                    AND json_valid(e.payload) THEN
	                 CASE e.type
	                   WHEN 'issue.created' THEN json_extract(e.payload, '$.labels', '$.owner', '$.links')
	                   WHEN 'issue.closed' THEN CASE WHEN json_type(e.payload, '$.reason') = 'text' THEN json_extract(e.payload, '$.reason') END
	                   WHEN 'issue.assigned' THEN CASE WHEN json_type(e.payload, '$.owner') = 'text' THEN json_extract(e.payload, '$.owner') END
	                   WHEN 'issue.assignment_renewed' THEN CASE WHEN json_type(e.payload, '$.owner') = 'text' THEN json_extract(e.payload, '$.owner') END
	                   WHEN 'issue.priority_set' THEN CASE WHEN json_type(e.payload, '$.priority') = 'integer' THEN CAST(json_extract(e.payload, '$.priority') AS TEXT) END
	                   WHEN 'issue.labeled' THEN CASE WHEN json_type(e.payload, '$.label') = 'text' THEN json_extract(e.payload, '$.label') END
	                   WHEN 'issue.unlabeled' THEN CASE WHEN json_type(e.payload, '$.label') = 'text' THEN json_extract(e.payload, '$.label') END
	                   WHEN 'issue.linked' THEN json_extract(e.payload, '$.type', '$.to_short_id')
	                   WHEN 'issue.unlinked' THEN json_extract(e.payload, '$.type', '$.to_short_id')
	                 END
	             END` + exposedCols + `
	      FROM events e
	      JOIN projects p ON p.id = e.project_id
	      LEFT JOIN issues i ON i.id = e.issue_id
	      LEFT JOIN issues iu ON e.issue_id IS NULL AND e.issue_uid IS NOT NULL AND iu.uid = e.issue_uid
	      WHERE ` + strings.Join(conds, " AND ") + ` ORDER BY e.id ASC`
	return q, args
}

func digestInWindowFallback(ctx context.Context, d *Store, p db.EventsInWindowParams) (db.DigestResult, error) {
	events, err := d.EventsInWindow(ctx, p)
	if err != nil {
		return db.DigestResult{}, err
	}
	projects, err := d.ListProjectsIncludingArchived(ctx)
	if err != nil {
		return db.DigestResult{}, err
	}
	names := make(map[int64]string, len(projects))
	for _, project := range projects {
		names[project.ID] = project.Name
	}
	builder := db.NewDigestBuilder()
	for _, e := range events {
		if name, ok := names[e.ProjectID]; ok {
			e.ProjectName = name
		}
		builder.AddEvent(e)
	}
	return builder.Build(), nil
}

// children of parentIssueID since the given timestamp, EXCLUDING any prior
// close of excludeIssueID itself. Ordered by created_at DESC so callers can
// render the most recent closures first.
//
// Used by the sibling-close throttle (spec §3.9) and the repeated-message
// guard (§3.10). The exclude filter keeps a reopen→re-close cycle on the
// same issue from matching its own prior close: the guards are intended to
// compare against SIBLING issues, not the issue currently being closed.
//
// Links are project-independent edges (storage v16), so the sibling cohort
// is defined by the parent edge alone and spans projects: a child closed in
// another ACTIVE project counts. Scoping to one project would let an actor
// bypass the close guards by distributing sibling closes across projects.
// A sibling whose project is archived (projects.deleted_at IS NOT NULL) is
// excluded, matching the child/ready/close queries: hidden archived work
// must not refuse an active child's close.
//
// The same scoped projection used by EventsInWindow is sufficient here — the
// guards only need id, issue_short_id, actor, payload, and created_at; the
// wider uid/related columns stay zero-valued.
func (d *Store) RecentSiblingCloses(
	ctx context.Context,
	parentIssueID, excludeIssueID int64,
	actor string,
	since time.Time,
) ([]db.Event, error) {
	const q = `SELECT e.id, e.project_id, e.project_name, e.issue_id,
	                  i.short_id,
	                  e.type, e.actor, e.payload, e.created_at
	           FROM events e
	           JOIN links l ON l.from_issue_id = e.issue_id
	           JOIN issues i ON i.id = e.issue_id
	           JOIN projects cp ON cp.id = i.project_id
	           WHERE e.type = 'issue.closed'
	             AND e.actor = ?
	             AND e.created_at >= ?
	             AND l.type = 'parent'
	             AND l.to_issue_id = ?
	             AND e.issue_id <> ?
	             AND cp.deleted_at IS NULL
	           ORDER BY e.created_at DESC`
	rows, err := d.QueryContext(ctx, q,
		actor, since.UTC().Format(sqliteTimeFormat),
		parentIssueID, excludeIssueID)
	if err != nil {
		return nil, fmt.Errorf("recent sibling closes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []db.Event
	for rows.Next() {
		var e db.Event
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.ProjectName, &e.IssueID,
			&e.IssueShortID, &e.Type, &e.Actor, &e.Payload, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan recent sibling close: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// RecentSameMessageClose returns the most recent issue.closed event from
// RecentSiblingCloses whose payload's normalized message equals
// normalizedMessage and whose reason is "done" or "audit-no-change".
// Used by the repeated-message guard (§3.10) to refuse a second sibling
// close that reuses the same prose under the same parent within a short
// window. Returns (nil, nil) when no match exists.
//
// The reason filter mirrors the spec: wontfix, duplicate, and superseded
// closes can legitimately reuse boilerplate (e.g. "out of scope"), so
// they are exempt; only the open-ended done / audit-no-change reasons
// are policed.
//
// Callers (the daemon) are expected to pre-normalize normalizedMessage
// using the same rules as normalizeMessageDB below — both sides apply
// the same trim/lowercase/punctuation rules so a literal copy-paste
// matches even when the surrounding whitespace differs.
func (d *Store) RecentSameMessageClose(
	ctx context.Context,
	parentIssueID, excludeIssueID int64,
	actor, normalizedMessage string,
	since time.Time,
) (*db.Event, error) {
	siblings, err := d.RecentSiblingCloses(ctx, parentIssueID, excludeIssueID, actor, since)
	if err != nil {
		return nil, err
	}
	for i := range siblings {
		var p struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(siblings[i].Payload), &p); err != nil {
			continue
		}
		if p.Reason != "done" && p.Reason != "audit-no-change" {
			continue
		}
		if db.NormalizeCloseMessage(p.Message) == normalizedMessage {
			return &siblings[i], nil
		}
	}
	return nil, nil
}

// EffectiveCloseMessages returns the close message each closed issue of
// projectID still rests on. Status history is read by issue UID in every
// project, because a move leaves an issue's earlier events where they were.
func (d *Store) EffectiveCloseMessages(ctx context.Context, projectID int64, issueUIDs []string) (map[string]string, error) {
	if len(issueUIDs) == 0 {
		return map[string]string{}, nil
	}
	encoded, err := json.Marshal(issueUIDs)
	if err != nil {
		return nil, err
	}
	eventTypes := db.FoldStatusEventTypes()
	args := []any{projectID, string(encoded)}
	for _, eventType := range eventTypes {
		args = append(args, eventType)
	}
	rows, err := d.QueryContext(ctx, `
 SELECT e.uid, e.origin_instance_uid, p.uid, e.issue_uid, e.related_issue_uid,
        e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
 FROM events e JOIN projects p ON p.id = e.project_id
 WHERE e.issue_uid IN (SELECT candidate.uid FROM issues candidate
                        WHERE candidate.project_id = ? AND candidate.uid IN (SELECT value FROM json_each(?)))
   AND e.type IN (?`+strings.Repeat(",?", len(eventTypes)-1)+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("effective close messages: %w", err)
	}
	events, err := scanFederationFoldEvents(rows)
	if err != nil {
		return nil, err
	}
	return db.EffectiveCloseMessages(events), nil
}

// MaxLocalOriginEventID returns the largest events.id row whose project_id
// matches and whose origin_instance_uid is this database's instance. Federation
// uses it to seed the push cursor at "everything we authored so far". Returns 0
// when no matching rows exist.
func (d *Store) MaxLocalOriginEventID(ctx context.Context, projectID int64) (int64, error) {
	var n sql.NullInt64
	if err := d.QueryRowContext(ctx, `
		SELECT MAX(id)
		  FROM events
		 WHERE project_id = ?
		   AND origin_instance_uid = ?
		   AND `+federationPushEventTypeCondition("type"),
		projectID, d.InstanceUID()).Scan(&n); err != nil {
		return 0, fmt.Errorf("max local-origin event id: %w", err)
	}
	if !n.Valid {
		return 0, nil
	}
	return n.Int64, nil
}

// MaxFederationBaselineEventID returns the largest events.id row of type
// federation snapshot whose id is at least sinceEventID, scoped to projectID.
// Federation's status report uses this to declare "baseline materialized
// through" the highest snapshot at or above the replay horizon. Returns 0 when
// no matching snapshot exists.
func (d *Store) MaxFederationBaselineEventID(ctx context.Context, projectID, sinceEventID int64) (int64, error) {
	var n sql.NullInt64
	if err := d.QueryRowContext(ctx, `
		SELECT MAX(id)
		  FROM events
		 WHERE project_id = ?
		   AND type IN (`+db.FederationSnapshotEventTypesSQL()+`)
		   AND id >= ?`,
		projectID, sinceEventID).Scan(&n); err != nil {
		return 0, fmt.Errorf("max federation baseline event id: %w", err)
	}
	if !n.Valid {
		return 0, nil
	}
	return n.Int64, nil
}

// PurgeResetCheck returns the maximum purge_reset_after_event_id strictly
// greater than afterID, optionally constrained to a project. Returns 0 when
// no matching row exists in either purge_log or project_purge_log. The strict
// > semantics align with the spec §2.6 reservation: every reserved cursor is
// greater than every real events.id at the moment of the purge, so cursor ==
// reservedID means the client is already past it and does not need a reset.
//
// projectID == 0 = cross-project (no filter).
func (d *Store) PurgeResetCheck(ctx context.Context, afterID, projectID int64) (int64, error) {
	pf := purgeResetProjectFilter(projectID)
	q := `SELECT MAX(c) FROM (
	        SELECT MAX(purge_reset_after_event_id) AS c FROM purge_log
	         WHERE purge_reset_after_event_id IS NOT NULL AND purge_reset_after_event_id > ?` +
		pf + `
	        UNION ALL
	        SELECT MAX(purge_reset_after_event_id) AS c FROM project_purge_log
	         WHERE purge_reset_after_event_id IS NOT NULL AND purge_reset_after_event_id > ?` +
		pf + `
	      )`
	args := []any{afterID}
	if projectID != 0 {
		args = append(args, projectID)
	}
	args = append(args, afterID)
	if projectID != 0 {
		args = append(args, projectID)
	}
	var n sql.NullInt64
	if err := d.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("purge reset check: %w", err)
	}
	attributionReset, err := d.attributionUIResetAfter(ctx, afterID, projectID)
	if err != nil {
		return 0, err
	}
	formerProjectReset, err := db.ProjectStreamResetAfter(ctx, d, afterID, projectID)
	if err != nil {
		return 0, err
	}
	return max(n.Int64, attributionReset, formerProjectReset), nil
}

// purgeResetProjectFilter returns a SQL fragment that filters purge_log or
// project_purge_log rows by project_id when projectID != 0, or an empty
// string for a cross-project (global) query.
func purgeResetProjectFilter(projectID int64) string {
	if projectID == 0 {
		return ""
	}
	return ` AND project_id = ?`
}

func eventSubjectAndTypeFilters(conds []string, args []any, issueUID string, types []string) ([]string, []any) {
	if issueUID != "" {
		conds = append(conds, "e.issue_uid = ?")
		args = append(args, issueUID)
	}
	if len(types) > 0 {
		conds = append(conds, "e.type IN ("+uiSQLitePlaceholders(len(types))+")")
		for _, eventType := range types {
			args = append(args, eventType)
		}
	}
	return conds, args
}
