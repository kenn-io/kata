package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	katauid "go.kenn.io/kata/internal/uid"
)

const eventSelect = `SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, p.uid, e.project_name,
       e.issue_id, e.issue_uid, i.short_id, e.related_issue_id, e.related_issue_uid, ri.short_id,
       e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.content_hash, e.created_at
  FROM events e
  JOIN projects p ON p.id = e.project_id
  LEFT JOIN issues i ON i.id = e.issue_id OR (e.issue_id IS NULL AND e.issue_uid IS NOT NULL AND i.uid = e.issue_uid)
  LEFT JOIN issues ri ON ri.id = e.related_issue_id OR (e.related_issue_id IS NULL AND e.related_issue_uid IS NOT NULL AND ri.uid = e.related_issue_uid)`

type eventInsert struct {
	ProjectID         int64
	ProjectUID        string
	ProjectName       string
	IssueID           *int64
	IssueUID          *string
	RelatedIssueID    *int64
	RelatedIssueUID   *string
	Type              string
	Actor             string
	Payload           string
	UID               string
	OriginInstanceUID string
	HLC               *db.EventHLCTimestamp
	CreatedAt         string
	ContentHash       string
	SkipRelay         bool
}

// MaxEventID returns the current event high-water mark.
func (s *Store) MaxEventID(ctx context.Context) (int64, error) {
	var value sql.NullInt64
	if err := s.QueryRowContext(ctx, `SELECT MAX(id) FROM events`).Scan(&value); err != nil {
		return 0, mapSQLError(err, nil)
	}
	return value.Int64, nil
}

const maxPrefixIndexRanges = 16

// EventsAfter returns an ascending, bounded event page.
func (s *Store) EventsAfter(ctx context.Context, params db.EventsAfterParams) ([]db.Event, error) {
	query, args := eventsAfterQuery(ctx, params)
	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	events := make([]db.Event, 0)
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, mapSQLError(err, nil)
	}
	if err := rows.Close(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	projected := make([]db.Event, 0, len(events))
	lookup := eventIssueLookup(ctx, s)
	for _, event := range events {
		reset, err := lookup.RequiresProjectScopeReset(ctx, event)
		if err != nil {
			return nil, mapSQLError(err, nil)
		}
		if reset {
			if sourceUID := db.EventDepartureProjectUID(ctx, event); sourceUID != "" {
				project, projectErr := s.ProjectByUID(ctx, sourceUID)
				if errors.Is(projectErr, db.ErrNotFound) {
					event = db.ProjectScopeResetCursor(event)
				} else if projectErr != nil {
					return nil, mapSQLError(projectErr, nil)
				} else {
					event = db.ProjectScopeResetEventInProject(event, project)
				}
			} else {
				event = db.ProjectScopeResetEvent(event)
			}
		}
		projected = append(projected, event)
	}
	return projected, nil
}

func eventsAfterQuery(ctx context.Context, params db.EventsAfterParams) (string, []any) {
	if params.ProjectID != 0 && params.IssueUID == "" && !params.StatusHistory {
		if len(params.Types) == 0 && params.TypeFilter.Active() && len(params.TypeFilter.Prefixes) > 0 && params.TypeFilter.Valid() {
			ranges := params.TypeFilter.NormalizedPrefixRanges()
			if len(ranges) <= maxPrefixIndexRanges {
				return eventsAfterProjectTypePrefixQuery(ctx, params, ranges)
			}
		}
		if len(params.Types) > 0 && !params.TypeFilter.Active() {
			uniqueTypes := dedupePGEventTypes(params.Types)
			if len(uniqueTypes) <= maxPrefixIndexRanges {
				return eventsAfterProjectExactTypesQuery(ctx, params, uniqueTypes)
			}
		}
	}
	conditions := []string{"e.id > $1", "p.name <> $2"}
	args := []any{params.AfterID, db.SystemProjectName}
	conditions = append(conditions, authorizedEventStreamPredicate(ctx, &args))
	if params.ProjectID != 0 {
		conditions = append(conditions, projectEventsPredicate(params, &args))
	}
	if params.ThroughID != 0 {
		args = append(args, params.ThroughID)
		conditions = append(conditions, fmt.Sprintf("e.id <= $%d", len(args)))
	}
	conditions, args = eventSubjectAndTypeFilters(conditions, args, params.IssueUID, params.Types)
	if params.StatusHistory {
		conditions = append(conditions, db.StatusHistoryPredicate(func(key string) string {
			return "e.payload::jsonb -> '" + key + "' IS NOT NULL"
		}))
	}
	if params.TypeFilter.Active() {
		bind := numberedArg(&args)
		conditions = append(conditions, params.TypeFilter.Predicate(func(prefixes []string) string {
			return "EXISTS (SELECT 1 FROM unnest(" + bind(prefixes) + "::text[]) AS prefix WHERE starts_with(e.type, prefix))"
		}))
	}
	args = append(args, params.Limit)
	query := eventSelect + ` WHERE ` + strings.Join(conditions, " AND ") +
		fmt.Sprintf(` ORDER BY e.id ASC LIMIT $%d`, len(args))
	return query, args
}

func dedupePGEventTypes(types []string) []string {
	out := make([]string, 0, len(types))
	for _, t := range types {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

func eventsAfterProjectExactTypesQuery(ctx context.Context, params db.EventsAfterParams, types []string) (string, []any) {
	var (
		legs []string
		args []any
	)
	bind := numberedArg(&args)
	projectArg := bind(params.ProjectID)
	afterArg := bind(params.AfterID)
	systemArg := bind(db.SystemProjectName)
	limitArg := bind(params.Limit)
	throughClause := ""
	if params.ThroughID != 0 {
		throughClause = " AND e.id <= " + bind(params.ThroughID)
	}
	for i, eventType := range types {
		auth := authorizedEventStreamPredicate(ctx, &args)
		typeArg := bind(eventType)
		// Repeat the exact type as text_pattern_ops bounds so PostgreSQL's
		// generic planner estimates selective prefix-index cardinality rather
		// than walking events_pkey under ORDER BY e.id ASC LIMIT.
		legs = append(legs, fmt.Sprintf(
			`SELECT id FROM (SELECT e.id FROM events e JOIN projects p ON p.id = e.project_id WHERE e.project_id = %s AND e.type = %s::text AND e.type ~>=~ %s::text AND e.type ~<=~ %s::text AND e.id > %s%s AND p.name <> %s AND %s ORDER BY e.id ASC LIMIT %s) AS leg_%d`,
			projectArg, typeArg, typeArg, typeArg, afterArg, throughClause, systemArg, auth, limitArg, i+1,
		))
	}
	if db.EventQueryIncludesDepartures(params) {
		legs = appendPGProjectDepartureIDLeg(ctx, projectArg, afterArg, throughClause, systemArg, legs, &args)
	}
	return wrapPGProjectEventIDLegs(legs, limitArg), args
}

func eventsAfterProjectTypePrefixQuery(ctx context.Context, params db.EventsAfterParams, ranges []db.PrefixRange) (string, []any) {
	var (
		legs []string
		args []any
	)
	bind := numberedArg(&args)
	projectArg := bind(params.ProjectID)
	afterArg := bind(params.AfterID)
	systemArg := bind(db.SystemProjectName)
	limitArg := bind(params.Limit)
	throughClause := ""
	if params.ThroughID != 0 {
		throughClause = " AND e.id <= " + bind(params.ThroughID)
	}
	excludeClause := ""
	if len(ranges) > 0 && len(params.TypeFilter.ExcludePrefixes) > 0 {
		excludeClause = " AND NOT EXISTS (SELECT 1 FROM unnest(" + bind(params.TypeFilter.ExcludePrefixes) + "::text[]) AS prefix WHERE starts_with(e.type, prefix))"
	}
	legIndex := 0
	addExactLeg := func(eventType string) {
		legIndex++
		auth := authorizedEventStreamPredicate(ctx, &args)
		typeArg := bind(eventType)
		legs = append(legs, fmt.Sprintf(
			`SELECT id FROM (SELECT e.id FROM events e JOIN projects p ON p.id = e.project_id WHERE e.project_id = %s AND e.type = %s::text AND e.type ~>=~ %s::text AND e.type ~<=~ %s::text AND e.id > %s%s AND p.name <> %s AND %s ORDER BY e.id ASC LIMIT %s) AS leg_%d`,
			projectArg, typeArg, typeArg, typeArg, afterArg, throughClause, systemArg, auth, limitArg, legIndex,
		))
	}

	addExactLeg(db.ProjectScopeResetEventType)
	for _, r := range ranges {
		if r.Lower != db.ProjectScopeResetEventType && params.TypeFilter.Matches(r.Lower) {
			addExactLeg(r.Lower)
		}
		conds := []string{
			"e.project_id = " + projectArg,
			"e.type ~>~ " + bind(r.Lower) + "::text",
		}
		if r.HasUpper {
			conds = append(conds, "e.type ~<~ "+bind(r.Upper)+"::text")
		}
		if strings.HasPrefix(db.ProjectScopeResetEventType, r.Lower) && r.Lower != db.ProjectScopeResetEventType {
			conds = append(conds, "e.type <> "+bind(db.ProjectScopeResetEventType))
		}
		conds = append(conds, "e.id > "+afterArg, "p.name <> "+systemArg)
		if throughClause != "" {
			conds = append(conds, strings.TrimPrefix(throughClause, " AND "))
		}
		if excludeClause != "" {
			conds = append(conds, strings.TrimPrefix(excludeClause, " AND "))
		}
		conds = append(conds, authorizedEventStreamPredicate(ctx, &args))
		legs = append(legs, `SELECT e.id FROM events e JOIN projects p ON p.id = e.project_id WHERE `+strings.Join(conds, " AND "))
	}

	if db.EventQueryIncludesDepartures(params) {
		legs = appendPGProjectDepartureIDLeg(ctx, projectArg, afterArg, throughClause, systemArg, legs, &args)
	}

	return wrapPGProjectEventIDLegs(legs, limitArg), args
}

func appendPGProjectDepartureIDLeg(
	ctx context.Context,
	projectArg, afterArg, throughClause, systemArg string,
	legs []string,
	args *[]any,
) []string {
	conds := []string{
		"e.type = 'issue.moved'",
		"e.payload::jsonb->>'from_project_uid' = (SELECT uid FROM projects WHERE id = " + projectArg + ")",
		"e.project_id <> " + projectArg,
		"e.id > " + afterArg,
		"p.name <> " + systemArg,
	}
	if throughClause != "" {
		conds = append(conds, strings.TrimPrefix(throughClause, " AND "))
	}
	conds = append(conds, authorizedEventStreamPredicate(ctx, args))
	return append(legs, `SELECT e.id FROM events e JOIN projects p ON p.id = e.project_id WHERE `+strings.Join(conds, " AND "))
}

func wrapPGProjectEventIDLegs(legs []string, limitArg string) string {
	return `WITH matched(id) AS (` + strings.Join(legs, " UNION ALL ") + `),
top_ids(id) AS (SELECT id FROM matched ORDER BY id ASC LIMIT ` + limitArg + `)
SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, p.uid, e.project_name,
       e.issue_id, e.issue_uid, i.short_id, e.related_issue_id, e.related_issue_uid, ri.short_id,
       e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.content_hash, e.created_at
  FROM top_ids t
  JOIN events e ON e.id = t.id
  JOIN projects p ON p.id = e.project_id
  LEFT JOIN issues i ON i.id = e.issue_id OR (e.issue_id IS NULL AND e.issue_uid IS NOT NULL AND i.uid = e.issue_uid)
  LEFT JOIN issues ri ON ri.id = e.related_issue_id OR (e.related_issue_id IS NULL AND e.related_issue_uid IS NOT NULL AND ri.uid = e.related_issue_uid)
 ORDER BY e.id ASC`
}

// projectEventsPredicate matches a project's events and, unless the requested
// types rule them out, moves out of it. Leaving out the move branch lets
// PostgreSQL use the project index instead of reading other projects' events.
func projectEventsPredicate(params db.EventsAfterParams, args *[]any) string {
	bind := numberedArg(args)
	own := "e.project_id = " + bind(params.ProjectID)
	if !db.EventQueryIncludesDepartures(params) {
		return own
	}
	return "(" + own + ` OR (e.type='issue.moved' AND e.payload::jsonb->>'from_project_uid' =
            (SELECT uid FROM projects WHERE id = ` + bind(params.ProjectID) + `)))`
}

func eventsAfterTx(ctx context.Context, tx *sql.Tx, afterID int64) ([]db.Event, error) {
	rows, err := tx.QueryContext(ctx, eventSelect+` WHERE e.id > $1 ORDER BY e.id ASC`, afterID)
	if err != nil {
		return nil, mapSQLError(err, nil)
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
	return events, mapSQLError(rows.Err(), nil)
}

// EventsByUIDs resolves the requested event identities in caller order.
func (s *Store) EventsByUIDs(ctx context.Context, projectID int64, uids []string) ([]db.Event, error) {
	return eventsByUIDs(ctx, s, projectID, uids)
}

func eventsByUIDs(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectID int64, uids []string) ([]db.Event, error) {
	events := make([]db.Event, 0, len(uids))
	if len(uids) == 0 {
		return events, nil
	}
	rows, err := q.QueryContext(ctx, eventSelect+` WHERE e.project_id = $1 AND e.uid = ANY($2::text[])`, projectID, uids)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	found := make(map[string]db.Event, len(uids))
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		found[event.UID] = event
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	for _, uid := range uids {
		event, ok := found[uid]
		if !ok {
			return nil, db.ErrNotFound
		}
		events = append(events, event)
	}
	return events, nil
}

// eventsByUIDsAnyProject resolves events by UID across project boundaries.
// Pulled move pages may store source-project history in foreign projects while
// materializing the route project, so single-project filtering cannot resolve
// every pulled UID.
func eventsByUIDsAnyProject(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, uids []string) ([]db.Event, error) {
	events := make([]db.Event, 0, len(uids))
	if len(uids) == 0 {
		return events, nil
	}
	rows, err := q.QueryContext(ctx, eventSelect+` WHERE e.uid = ANY($1::text[])`, uids)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	found := make(map[string]db.Event, len(uids))
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		found[event.UID] = event
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	for _, uid := range uids {
		event, ok := found[uid]
		if !ok {
			return nil, db.ErrNotFound
		}
		events = append(events, event)
	}
	return events, nil
}

// EventsInWindow returns events in the inclusive timestamp window.
func (s *Store) EventsInWindow(ctx context.Context, params db.EventsInWindowParams) ([]db.Event, error) {
	conditions := []string{"e.created_at >= $1", "e.created_at <= $2", "p.name <> $3"}
	args := []any{params.Since, params.Until, db.SystemProjectName}
	conditions = append(conditions, authorizedEventPredicate(ctx, &args))
	if params.ProjectID != 0 {
		args = append(args, params.ProjectID)
		conditions = append(conditions, fmt.Sprintf("e.project_id = $%d", len(args)))
	}
	conditions, args = eventSubjectAndTypeFilters(conditions, args, params.IssueUID, params.Types)
	if len(params.Actors) > 0 {
		positions := make([]string, 0, len(params.Actors))
		for _, actor := range params.Actors {
			args = append(args, actor)
			positions = append(positions, fmt.Sprintf("$%d", len(args)))
		}
		conditions = append(conditions, "e.actor IN ("+strings.Join(positions, ",")+")")
	}
	rows, err := s.QueryContext(ctx,
		eventSelect+` WHERE `+strings.Join(conditions, " AND ")+` ORDER BY e.id ASC`, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	var events []db.Event
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, mapSQLError(err, nil)
	}
	if err := rows.Close(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	filtered := make([]db.Event, 0, len(events))
	lookup := eventIssueLookup(ctx, s)
	for _, event := range events {
		reset, err := lookup.RequiresProjectScopeReset(ctx, event)
		if err != nil {
			return nil, mapSQLError(err, nil)
		}
		if reset {
			continue
		}
		filtered = append(filtered, event)
	}
	return filtered, nil
}

// DigestInWindow folds events in the inclusive timestamp window into digest
// totals and per-actor issue summaries without buffering full event payloads.
func (s *Store) DigestInWindow(ctx context.Context, params db.EventsInWindowParams) (db.DigestResult, error) {
	if _, restricted := db.AuthorizedProjects(ctx); restricted {
		return digestInWindowFallback(ctx, s, params)
	}
	trackExposed := db.HasExposedIssues(ctx)
	query, args := digestInWindowQuery(params, trackExposed)
	rows, err := s.QueryContext(ctx, query, args...)
	if err != nil {
		return db.DigestResult{}, mapSQLError(err, nil)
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
				return db.DigestResult{}, err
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
				return db.DigestResult{}, err
			}
		}
		row.IssueUID = issueUID.String
		row.IssueShortID = issueShortID.String
		row.Detail = detail.String
		builder.AddRow(row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return db.DigestResult{}, mapSQLError(err, nil)
	}
	if err := rows.Close(); err != nil {
		return db.DigestResult{}, mapSQLError(err, nil)
	}
	if len(pendingUIDs) > 0 {
		lookup := eventIssueLookup(ctx, s)
		for uid := range pendingUIDs {
			issue, err := lookup.IssueByUID(uid)
			if errors.Is(err, db.ErrNotFound) {
				continue
			}
			if err != nil {
				return db.DigestResult{}, mapSQLError(err, nil)
			}
			db.RecordExposedIssue(ctx, issue.ID)
		}
	}
	return builder.Build(), nil
}

func digestInWindowQuery(params db.EventsInWindowParams, trackExposed bool) (string, []any) {
	conditions := []string{"e.created_at >= $1", "e.created_at <= $2", "p.name <> $3"}
	args := []any{params.Since, params.Until, db.SystemProjectName}
	if params.ProjectID != 0 {
		args = append(args, params.ProjectID)
		conditions = append(conditions, fmt.Sprintf("e.project_id = $%d", len(args)))
	}
	conditions, args = eventSubjectAndTypeFilters(conditions, args, params.IssueUID, params.Types)
	if len(params.Actors) > 0 {
		positions := make([]string, 0, len(params.Actors))
		for _, actor := range params.Actors {
			args = append(args, actor)
			positions = append(positions, fmt.Sprintf("$%d", len(args)))
		}
		conditions = append(conditions, "e.actor IN ("+strings.Join(positions, ",")+")")
	}
	exposedCols := ""
	if trackExposed {
		exposedCols = ", COALESCE(e.issue_id, iu.id), e.related_issue_id, e.related_issue_uid"
	}
	query := `SELECT e.project_id, p.name, e.issue_uid, COALESCE(i.short_id, iu.short_id),
       e.type, e.actor,
       CASE e.type
         WHEN 'issue.created' THEN
           CASE WHEN pj.j IS NOT NULL AND (pj.j ?| ARRAY['labels','owner','links'])
             THEN jsonb_build_array(pj.j->'labels', pj.j->'owner', pj.j->'links')::text
           END
         WHEN 'issue.closed' THEN
           CASE WHEN jsonb_typeof(pj.j->'reason') = 'string' THEN pj.j->>'reason' END
         WHEN 'issue.assigned' THEN
           CASE WHEN jsonb_typeof(pj.j->'owner') = 'string' THEN pj.j->>'owner' END
         WHEN 'issue.assignment_renewed' THEN
           CASE WHEN jsonb_typeof(pj.j->'owner') = 'string' THEN pj.j->>'owner' END
         WHEN 'issue.priority_set' THEN
           CASE WHEN jsonb_typeof(pj.j->'priority') = 'number' THEN pj.j->>'priority' END
         WHEN 'issue.labeled' THEN
           CASE WHEN jsonb_typeof(pj.j->'label') = 'string' THEN pj.j->>'label' END
         WHEN 'issue.unlabeled' THEN
           CASE WHEN jsonb_typeof(pj.j->'label') = 'string' THEN pj.j->>'label' END
         WHEN 'issue.linked' THEN
           CASE WHEN pj.j IS NOT NULL THEN jsonb_build_array(pj.j->'type', pj.j->'to_short_id')::text END
         WHEN 'issue.unlinked' THEN
           CASE WHEN pj.j IS NOT NULL THEN jsonb_build_array(pj.j->'type', pj.j->'to_short_id')::text END
         WHEN 'issue.links_changed' THEN e.payload
         ELSE NULL
       END` + exposedCols + `
  FROM events e
  JOIN projects p ON p.id = e.project_id
  LEFT JOIN issues i ON i.id = e.issue_id
  LEFT JOIN issues iu ON e.issue_id IS NULL AND e.issue_uid IS NOT NULL AND iu.uid = e.issue_uid
  LEFT JOIN LATERAL (
    SELECT e.payload::jsonb AS j
     WHERE e.type IN (
       'issue.created', 'issue.closed', 'issue.assigned', 'issue.assignment_renewed',
       'issue.priority_set', 'issue.labeled', 'issue.unlabeled',
       'issue.linked', 'issue.unlinked'
     )
       AND e.payload IS JSON OBJECT
  ) pj ON true
 WHERE ` + strings.Join(conditions, " AND ") + ` ORDER BY e.id ASC`
	return query, args
}

func digestInWindowFallback(ctx context.Context, s *Store, params db.EventsInWindowParams) (db.DigestResult, error) {
	events, err := s.EventsInWindow(ctx, params)
	if err != nil {
		return db.DigestResult{}, err
	}
	projects, err := s.ListProjectsIncludingArchived(ctx)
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
func (s *Store) MaxLocalOriginEventID(ctx context.Context, projectID int64) (int64, error) {
	var value sql.NullInt64
	if err := s.QueryRowContext(ctx, `SELECT MAX(id) FROM events
      WHERE project_id = $1 AND origin_instance_uid = $2 AND `+
		pgFederationPushEventTypeCondition("type"), projectID, s.instanceUID).Scan(&value); err != nil {
		return 0, mapSQLError(err, nil)
	}
	return value.Int64, nil
}

// MaxFederationBaselineEventID returns the newest snapshot event at or after a cursor.
func (s *Store) MaxFederationBaselineEventID(ctx context.Context, projectID, sinceEventID int64) (int64, error) {
	var value sql.NullInt64
	if err := s.QueryRowContext(ctx, `SELECT MAX(id) FROM events
      WHERE project_id = $1 AND type IN (`+db.FederationSnapshotEventTypesSQL()+`) AND id >= $2`, projectID, sinceEventID).Scan(&value); err != nil {
		return 0, mapSQLError(err, nil)
	}
	return value.Int64, nil
}

// InsertCloseThrottledEvent records an audit event for a refused close.
func (s *Store) InsertCloseThrottledEvent(
	ctx context.Context,
	issueID int64,
	actor string,
	payload db.CloseThrottledPayload,
) (db.Event, error) {
	var event db.Event
	err := s.withSerializableTx(ctx, func(tx *sql.Tx) error {
		issue, project, err := lockedIssueTx(ctx, tx, issueID, false)
		if err != nil {
			return err
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal close.throttled payload: %w", err)
		}
		event, err = s.insertEventTx(ctx, tx,
			issueEventInput(issue, project, "close.throttled", actor, string(body)))
		return err
	})
	return event, err
}

// RecentSiblingCloses returns recent closes by one actor on direct siblings
// under an active parent relationship.
func (s *Store) RecentSiblingCloses(
	ctx context.Context,
	parentIssueID int64,
	excludeIssueID int64,
	actor string,
	since time.Time,
) ([]db.Event, error) {
	rows, err := s.QueryContext(ctx, eventSelect+`
  JOIN links sibling_link ON sibling_link.from_issue_id = e.issue_id
  JOIN projects child_project ON child_project.id = i.project_id
 WHERE e.type = 'issue.closed'
   AND e.actor = $1
   AND e.created_at >= $2
   AND sibling_link.type = 'parent'
   AND sibling_link.to_issue_id = $3
   AND e.issue_id <> $4
   AND child_project.deleted_at IS NULL
 ORDER BY e.created_at DESC, e.id DESC`,
		actor, formatStoredTime(since), parentIssueID, excludeIssueID,
	)
	if err != nil {
		return nil, fmt.Errorf("recent sibling closes: %w", mapSQLError(err, nil))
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
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recent sibling closes: %w", mapSQLError(err, nil))
	}
	return events, nil
}

// RecentSameMessageClose finds the newest qualifying sibling close with the
// same normalized prose.
func (s *Store) RecentSameMessageClose(
	ctx context.Context,
	parentIssueID int64,
	excludeIssueID int64,
	actor string,
	normalizedMessage string,
	since time.Time,
) (*db.Event, error) {
	events, err := s.RecentSiblingCloses(ctx, parentIssueID, excludeIssueID, actor, since)
	if err != nil {
		return nil, err
	}
	for index := range events {
		var payload struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(events[index].Payload), &payload); err != nil {
			continue
		}
		if payload.Reason != "done" && payload.Reason != "audit-no-change" {
			continue
		}
		if db.NormalizeCloseMessage(payload.Message) == normalizedMessage {
			return &events[index], nil
		}
	}
	return nil, nil
}

// EffectiveCloseMessages returns the close message each closed issue of
// projectID still rests on. Status history is read by issue UID in every
// project, because a move leaves an issue's earlier events where they were.
func (s *Store) EffectiveCloseMessages(ctx context.Context, projectID int64, issueUIDs []string) (map[string]string, error) {
	if len(issueUIDs) == 0 {
		return map[string]string{}, nil
	}
	rows, err := s.QueryContext(ctx, `
 SELECT e.uid, e.origin_instance_uid, p.uid, e.issue_uid, e.related_issue_uid,
        e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
 FROM events e JOIN projects p ON p.id = e.project_id
 WHERE e.issue_uid IN (SELECT candidate.uid FROM issues candidate
                        WHERE candidate.project_id = $1 AND candidate.uid = ANY($2::text[]))
   AND e.type = ANY($3::text[])`, projectID, issueUIDs, db.FoldStatusEventTypes())
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	events, err := scanFederationFoldEvents(rows)
	if err != nil {
		return nil, err
	}
	return db.EffectiveCloseMessages(events), nil
}

func (s *Store) insertEventTx(ctx context.Context, tx *sql.Tx, input eventInsert) (db.Event, error) {
	eventUID := input.UID
	var err error
	if eventUID == "" {
		eventUID, err = katauid.New()
		if err != nil {
			return db.Event{}, fmt.Errorf("generate event uid: %w", err)
		}
	}
	originInstanceUID := input.OriginInstanceUID
	if originInstanceUID == "" {
		originInstanceUID = s.instanceUID
	}
	createdAt := input.CreatedAt
	if createdAt == "" {
		createdAt = nowStoredTimestamp()
	}
	actor := input.Actor
	if input.ContentHash == "" && originInstanceUID == s.instanceUID && input.Type != db.ProjectScopeResetEventType {
		actor, err = effectiveLocalEventActorTx(ctx, tx, input.ProjectID, actor)
		if err != nil {
			return db.Event{}, err
		}
	}
	// Local HLC values must advance even when unrelated projects emit events
	// concurrently. Scope the advisory key to this schema so isolated stores
	// sharing one database do not serialize each other.
	if err := lockEventSequenceTx(ctx, tx); err != nil {
		return db.Event{}, err
	}
	var hlc db.EventHLCTimestamp
	if input.HLC != nil {
		hlc = *input.HLC
	} else {
		hlc, err = s.nextEventHLCTx(ctx, tx, time.Now().UTC())
		if err != nil {
			return db.Event{}, err
		}
	}
	// Explicit event identity belongs to replay/ingest; never rewrite its bytes.
	if input.UID == "" && input.OriginInstanceUID == "" && input.ContentHash == "" {
		input.Payload, err = db.StampEventTeammate(ctx, input.Type, input.Payload)
		if err != nil {
			return db.Event{}, err
		}
		input.Payload, err = db.StampEventTranscript(ctx, input.Type, input.ProjectName, input.Payload)
		if err != nil {
			return db.Event{}, err
		}
	}
	hash := input.ContentHash
	if hash == "" {
		hash, err = db.EventContentHash(db.EventHashInput{
			UID: eventUID, OriginInstanceUID: originInstanceUID,
			ProjectUID: input.ProjectUID, ProjectName: input.ProjectName,
			IssueUID: input.IssueUID, RelatedIssueUID: input.RelatedIssueUID,
			Type: input.Type, Actor: actor, HLCPhysicalMS: hlc.PhysicalMS,
			HLCCounter: hlc.Counter, CreatedAt: createdAt,
			Payload: jsontext.Value(input.Payload),
		})
		if err != nil {
			return db.Event{}, fmt.Errorf("hash event content: %w", err)
		}
	}
	var eventID int64
	err = tx.QueryRowContext(ctx, `INSERT INTO events(
		  uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid,
		  related_issue_id, related_issue_uid, type, actor, payload,
		  hlc_physical_ms, hlc_counter, content_hash, created_at
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) RETURNING id`,
		eventUID, originInstanceUID, input.ProjectID, input.ProjectName, input.IssueID, input.IssueUID,
		input.RelatedIssueID, input.RelatedIssueUID, input.Type, actor, input.Payload,
		hlc.PhysicalMS, hlc.Counter, hash, createdAt,
	).Scan(&eventID)
	if err != nil {
		return db.Event{}, mapSQLError(err, nil)
	}
	if err := recordEventHLCTx(ctx, tx, hlc); err != nil {
		return db.Event{}, err
	}
	event, err := scanEvent(tx.QueryRowContext(ctx, eventSelect+` WHERE e.id = $1`, eventID))
	if err != nil {
		return db.Event{}, err
	}
	if input.Type != db.ProjectScopeResetEventType && (!input.SkipRelay || input.Type != "issue.close_history") {
		if input.ContentHash == "" {
			if err := s.recordNativeRootAttributionTx(ctx, tx, event); err != nil {
				return db.Event{}, err
			}
		} else if err := s.attachStoredRootReceiptTx(ctx, tx, event); err != nil {
			return db.Event{}, err
		}
	}
	if !input.SkipRelay && input.Type != db.ProjectScopeResetEventType {
		if err := s.queueRelaySourceTx(ctx, tx, event); err != nil {
			return db.Event{}, err
		}
	}
	return event, nil
}

func effectiveLocalEventActorTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	requestedActor string,
) (string, error) {
	return effectiveLocalMutationActorTx(ctx, tx, projectID, requestedActor)
}

func effectiveLocalMutationActorTx(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	requestedActor string,
) (string, error) {
	var actor string
	err := tx.QueryRowContext(ctx, `SELECT bound_actor FROM federation_bindings
WHERE project_id=$1 AND role=$2 AND enabled=1 AND push_enabled=1 AND relay_config IS NULL`,
		projectID, string(db.FederationRoleSpoke)).Scan(&actor)
	if errors.Is(err, sql.ErrNoRows) {
		return requestedActor, nil
	}
	if err != nil {
		return "", mapSQLError(err, nil)
	}
	if actor = strings.TrimSpace(actor); actor != "" {
		return actor, nil
	}
	return requestedActor, nil
}

func lockEventSequenceTx(ctx context.Context, tx db.Transaction) error {
	if _, err := tx.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtext(current_schema()), hashtext('events_sequence'))`); err != nil {
		return mapSQLError(err, nil)
	}
	return nil
}

// eventClockSetting names a transaction-local setting that carries the newest
// clock value this transaction has written. It needs no table: PostgreSQL
// discards it at commit or rollback, so it never outlives the transaction.
const eventClockSetting = "kata.event_hlc"

// nextEventHLCTx returns the next local clock value. The caller holds the event
// sequence lock, so every other writer's events are committed and visible to a
// new statement. A separate READ COMMITTED connection reads the newest value:
// reading it inside the caller's serializable snapshot took a predicate lock
// on the clock index and made a concurrent writer repeat its whole transaction.
// That connection cannot see this transaction's own events, so the setting
// supplies them.
func (s *Store) nextEventHLCTx(ctx context.Context, tx *sql.Tx, now time.Time) (db.EventHLCTimestamp, error) {
	if s.eventClockDB == nil {
		return db.EventHLCTimestamp{}, errors.New("postgres event clock reader is unavailable")
	}
	reader, err := s.eventClockDB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		return db.EventHLCTimestamp{}, mapSQLError(err, nil)
	}
	defer func() { _ = reader.Rollback() }()
	if _, err := reader.ExecContext(ctx, `LOCK TABLE events IN ACCESS SHARE MODE NOWAIT`); err != nil {
		return db.EventHLCTimestamp{}, mapSQLError(err, nil)
	}
	var last db.EventHLCTimestamp
	err = reader.QueryRowContext(ctx, `SELECT hlc_physical_ms, hlc_counter FROM events
      ORDER BY hlc_physical_ms DESC, hlc_counter DESC LIMIT 1`).Scan(&last.PhysicalMS, &last.Counter)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return db.EventHLCTimestamp{}, mapSQLError(err, nil)
	}
	if err := reader.Commit(); err != nil {
		return db.EventHLCTimestamp{}, mapSQLError(err, nil)
	}
	var written sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT current_setting($1, true)`, eventClockSetting).Scan(&written); err != nil {
		return db.EventHLCTimestamp{}, mapSQLError(err, nil)
	}
	// An unset setting reads as NULL; one that an earlier transaction set on
	// this connection reads as an empty string.
	var own db.EventHLCTimestamp
	if written.String != "" {
		own, err = parseEventClockSetting(written.String)
		if err != nil {
			return db.EventHLCTimestamp{}, err
		}
	}
	return db.AdvanceEventHLC(last, own, now), nil
}

// recordEventHLCTx keeps the larger of the setting and hlc. Fixed-width digits
// make the byte order of the text equal to the numeric order of the pair.
func recordEventHLCTx(ctx context.Context, tx *sql.Tx, hlc db.EventHLCTimestamp) error {
	value := fmt.Sprintf("%019d,%019d", hlc.PhysicalMS, hlc.Counter)
	if _, err := tx.ExecContext(ctx, `SELECT set_config($1,
  greatest(coalesce(current_setting($1, true), '') COLLATE "C", $2::text COLLATE "C"), true)`,
		eventClockSetting, value); err != nil {
		return mapSQLError(err, nil)
	}
	return nil
}

func parseEventClockSetting(value string) (db.EventHLCTimestamp, error) {
	physical, counter, found := strings.Cut(value, ",")
	var clock db.EventHLCTimestamp
	var err error
	if clock.PhysicalMS, err = strconv.ParseInt(physical, 10, 64); err != nil || !found {
		return db.EventHLCTimestamp{}, fmt.Errorf("invalid %s setting %q", eventClockSetting, value)
	}
	if clock.Counter, err = strconv.ParseInt(counter, 10, 64); err != nil {
		return db.EventHLCTimestamp{}, fmt.Errorf("invalid %s setting %q", eventClockSetting, value)
	}
	return clock, nil
}

func scanEvent(row rowScanner) (db.Event, error) {
	var event db.Event
	var createdAt string
	err := row.Scan(
		&event.ID, &event.UID, &event.OriginInstanceUID, &event.ProjectID, &event.ProjectUID, &event.ProjectName,
		&event.IssueID, &event.IssueUID, &event.IssueShortID, &event.RelatedIssueID, &event.RelatedIssueUID,
		&event.RelatedIssueShortID, &event.Type, &event.Actor, &event.Payload, &event.HLCPhysicalMS,
		&event.HLCCounter, &event.ContentHash, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return db.Event{}, db.ErrNotFound
	}
	if err != nil {
		return db.Event{}, mapSQLError(err, nil)
	}
	event.CreatedAt, err = parseStoredTime(createdAt)
	if err != nil {
		return db.Event{}, fmt.Errorf("parse event created_at: %w", err)
	}
	return event, nil
}

func eventSubjectAndTypeFilters(conditions []string, args []any, issueUID string, types []string) ([]string, []any) {
	bind := numberedArg(&args)
	if issueUID != "" {
		conditions = append(conditions, "e.issue_uid = "+bind(issueUID))
	}
	if len(types) > 0 {
		conditions = append(conditions, "e.type = ANY("+bind(types)+"::text[])")
	}
	return conditions, args
}
