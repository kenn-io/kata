package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

type federatedLinkRow struct {
	id        int64
	fromID    int64
	toID      int64
	fromUID   string
	toUID     string
	typ       string
	author    string
	createdAt string
}

func (row federatedLinkRow) key() db.FoldLinkKey {
	return db.FoldLinkKey{FromUID: row.fromUID, ToUID: row.toUID, Type: row.typ}
}

func federationBindingTransitionState(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
) (*db.FederationBinding, error) {
	previous, err := scanFederationBinding(tx.QueryRowContext(ctx,
		federationBindingSelect+` WHERE project_id=$1 FOR UPDATE`, projectID))
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &previous, nil
}

func reconcileFederationBindingTransitionLinks(
	ctx context.Context,
	tx *sql.Tx,
	previous *db.FederationBinding,
	current db.FederationBinding,
) error {
	if previous != nil && previous.Enabled {
		remainingProjectIDs, err := federationBindingGroupProjectIDs(ctx, tx, *previous)
		if err != nil {
			return err
		}
		m := newFederatedLinkGroupMaterialization(remainingProjectIDs, 0)
		if err := reconcileFederatedLinkGroup(ctx, tx, m, nil); err != nil {
			return err
		}
		stillMember := slices.Contains(remainingProjectIDs, previous.ProjectID)
		if !stillMember {
			if err := removeFederatedBoundaryLinksBetweenProjectAndGroup(
				ctx, tx, previous.ProjectID, remainingProjectIDs,
			); err != nil {
				return err
			}
		}
	}
	if !current.Enabled {
		return nil
	}
	currentProjectIDs, err := federationBindingGroupProjectIDs(ctx, tx, current)
	if err != nil {
		return err
	}
	if err := removeIncompatibleFederatedBoundaryLinks(ctx, tx, current.ProjectID, currentProjectIDs); err != nil {
		return err
	}
	m := newFederatedLinkGroupMaterialization(currentProjectIDs, 0)
	return reconcileFederatedLinkGroup(ctx, tx, m, nil)
}

func normalizedFederationHubOrigin(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("invalid federation hub URL %q", raw)
	}
	scheme := strings.ToLower(parsed.Scheme)
	port := parsed.Port()
	switch scheme {
	case "http":
		if port == "" {
			port = "80"
		}
	case "https":
		if port == "" {
			port = "443"
		}
	default:
		return "", fmt.Errorf("invalid federation hub URL %q: unsupported scheme %q", raw, parsed.Scheme)
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(parsed.Hostname()), port), nil
}

func federationBindingGroupProjectIDs(
	ctx context.Context,
	tx *sql.Tx,
	current db.FederationBinding,
) ([]int64, error) {
	return federationBindingGroupProjectIDsWithLock(ctx, tx, current, true)
}

func federationBindingGroupProjectIDsWithLock(ctx context.Context, tx *sql.Tx, current db.FederationBinding, lock bool) ([]int64, error) {
	switch current.Role {
	case db.FederationRoleHub:
	case db.FederationRoleSpoke:
	default:
		return nil, fmt.Errorf("unsupported federation group role %q", current.Role)
	}
	currentOrigin := ""
	if current.Role == db.FederationRoleSpoke {
		var err error
		currentOrigin, err = normalizedFederationHubOrigin(current.HubURL)
		if err != nil {
			return nil, err
		}
	}
	query := federationBindingSelect + ` WHERE role=$1 AND enabled=1 ORDER BY project_id ASC`
	if lock {
		query += ` FOR UPDATE`
	}
	rows, err := tx.QueryContext(ctx, query, string(current.Role))
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	var projectIDs []int64
	for rows.Next() {
		candidate, err := scanFederationBinding(rows)
		if err != nil {
			return nil, err
		}
		if current.Role == db.FederationRoleSpoke {
			candidateOrigin, err := normalizedFederationHubOrigin(candidate.HubURL)
			if err != nil {
				if candidate.ProjectID == current.ProjectID {
					return nil, err
				}
				continue
			}
			if candidateOrigin != currentOrigin {
				continue
			}
		}
		projectIDs = append(projectIDs, candidate.ProjectID)
	}
	return projectIDs, mapSQLError(rows.Err(), nil)
}

func reconcileFederatedLinkGroup(
	ctx context.Context,
	tx *sql.Tx,
	m *federatedMaterialization,
	currentIssueIDs map[string]int64,
) error {
	projection, err := federationGroupFoldProjection(ctx, tx, m)
	if err != nil {
		return err
	}
	issueIDs, err := federationGroupIssueIDs(ctx, tx, m.groupProjectIDs, m.projectID, currentIssueIDs, m.issueScope)
	if err != nil {
		return err
	}
	existing, err := federatedLinkRows(ctx, tx, m.groupProjectIDs)
	if err != nil {
		return err
	}
	desired := map[db.FoldLinkKey]federatedLinkRow{}
	for _, edge := range projection.PresentLinks() {
		key, state := edge.Key, edge.State
		fromID, fromOK := issueIDs[key.FromUID]
		toID, toOK := issueIDs[key.ToUID]
		if !fromOK || !toOK {
			continue
		}
		fromUID, toUID := key.FromUID, key.ToUID
		if key.Type == "related" && fromID > toID {
			fromID, toID = toID, fromID
			fromUID, toUID = toUID, fromUID
		}
		row := federatedLinkRow{
			fromID: fromID, toID: toID, fromUID: fromUID, toUID: toUID,
			typ: key.Type, author: state.Author, createdAt: state.CreatedAt,
		}
		desired[row.key()] = row
	}
	if err := validateFederatedParentGraph(desired); err != nil {
		return err
	}
	var changedIssues []int64
	for key, row := range existing {
		if _, ok := desired[key]; ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM links WHERE id=$1`, row.id); err != nil {
			return mapSQLError(err, nil)
		}
		changedIssues = append(changedIssues, row.fromID, row.toID)
	}
	for key, row := range desired {
		author := nonEmptyFederationAuthor(row.author)
		if existingRow, ok := existing[key]; ok {
			if existingRow.fromID == row.fromID && existingRow.toID == row.toID && existingRow.author == author && (row.createdAt == "" || db.SameFederatedTimestamp(existingRow.createdAt, row.createdAt)) {
				continue
			}
			_, err := tx.ExecContext(ctx, `UPDATE links SET from_issue_id=$1,to_issue_id=$2,
from_issue_uid=$3,to_issue_uid=$4,type=$5,author=$6,created_at=COALESCE(NULLIF($7,''),created_at) WHERE id=$8`,
				row.fromID, row.toID, row.fromUID, row.toUID, row.typ, author, row.createdAt, existingRow.id)
			if err != nil {
				return mapSQLError(err, linkConstraintErrors)
			}
			changedIssues = append(changedIssues, existingRow.fromID, existingRow.toID, row.fromID, row.toID)
			continue
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO links(
from_issue_id,to_issue_id,from_issue_uid,to_issue_uid,type,author,created_at
) VALUES($1,$2,$3,$4,$5,$6,COALESCE(NULLIF($7,''),to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')))`,
			row.fromID, row.toID, row.fromUID, row.toUID, row.typ, author, row.createdAt)
		if err != nil {
			return mapSQLError(err, linkConstraintErrors)
		}
		changedIssues = append(changedIssues, row.fromID, row.toID)
	}
	return m.bumpUnbumpedRevisionsTx(ctx, tx, changedIssues)
}

func federationGroupFoldProjection(
	ctx context.Context,
	tx *sql.Tx,
	m *federatedMaterialization,
) (db.FoldProjection, error) {
	var events []db.FoldEvent
	var uncached []int64
	for _, projectID := range m.groupProjectIDs {
		if cached, ok := m.events[projectID]; ok {
			for _, event := range cached {
				if feddb.FederationEventAffectsLinks(event.Type) {
					events = append(events, event)
				}
			}
			continue
		}
		uncached = append(uncached, projectID)
	}
	if len(uncached) > 0 {
		if m.observeFold != nil {
			for _, projectID := range uncached {
				m.observeFold(projectID)
			}
		}
		fetched, err := federationFoldEventsForProjects(
			ctx, tx, uncached, feddb.FederationLinkAffectingEventTypes(),
		)
		if err != nil {
			return db.FoldProjection{}, err
		}
		events = append(events, fetched...)
	}
	events, err := filterRelayCrossProjectLinkEvents(ctx, tx, m.groupProjectIDs, events)
	if err != nil {
		return db.FoldProjection{}, err
	}
	return db.FoldEvents(events), nil
}

func newFederatedLinkGroupMaterialization(
	projectIDs []int64,
	currentProjectID int64,
) *federatedMaterialization {
	return &federatedMaterialization{
		projectID:       currentProjectID,
		groupProjectIDs: projectIDs,
		events:          map[int64][]db.FoldEvent{},
	}
}

func federationFoldEventsForProjects(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	eventTypes []string,
) ([]db.FoldEvent, error) {
	if len(projectIDs) == 0 {
		return nil, nil
	}
	query, args := federationFoldEventsForProjectsQuery(projectIDs, eventTypes, true)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	return scanFederationFoldEvents(rows)
}

func federationFoldEvents(ctx context.Context, tx *sql.Tx, projectID int64) ([]db.FoldEvent, error) {
	return federationFoldEventsScoped(ctx, tx, projectID, nil, nil)
}

func federationFoldEventsForIssues(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	issueScope []string,
) ([]db.FoldEvent, error) {
	return federationFoldEventsScoped(ctx, tx, projectID, nil, issueScope)
}

func federationFoldEventsScoped(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	eventTypes []string,
	issueScope []string,
) ([]db.FoldEvent, error) {
	query, args := federationFoldEventsQueryScoped(projectID, eventTypes, issueScope)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	return scanFederationFoldEvents(rows)
}

func federationCronFoldEvents(ctx context.Context, tx *sql.Tx, projectID int64) ([]db.FoldEvent, error) {
	rows, err := tx.QueryContext(ctx, `SELECT e.uid,e.origin_instance_uid,p.uid,e.issue_uid,
e.related_issue_uid,e.type,e.actor,e.payload,e.hlc_physical_ms,e.hlc_counter,e.created_at
FROM events e JOIN projects p ON p.id=e.project_id
WHERE e.project_id=$1 AND e.type LIKE 'cron.%' ORDER BY e.id ASC`, projectID)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	return scanFederationFoldEvents(rows)
}

func federationCronPullFoldEvents(ctx context.Context, tx *sql.Tx, projectID int64, runUIDs []string) ([]db.FoldEvent, error) {
	runJSON, err := json.Marshal(runUIDs)
	if err != nil {
		return nil, fmt.Errorf("marshal cron pull run uids: %w", err)
	}
	columns := `e.uid,e.origin_instance_uid,p.uid AS project_uid,e.issue_uid,
e.related_issue_uid,e.type,e.actor,e.payload,e.hlc_physical_ms,e.hlc_counter,e.created_at`
	source := ` FROM events e JOIN projects p ON p.id=e.project_id WHERE e.project_id=$1 AND `
	//nolint:gosec // Only fixed SQL and registered event types are concatenated; values stay bound.
	query := `SELECT uid,origin_instance_uid,project_uid,issue_uid,related_issue_uid,
type,actor,payload,hlc_physical_ms,hlc_counter,created_at FROM (
SELECT e.id,` + columns + source + `e.type LIKE 'cron.%' AND e.type IN (` + feddb.CronDefinitionEventTypesSQL() + `)
UNION ALL
SELECT e.id,` + columns + source + db.CronRunHistoryPredicateSQL(true) + `) combined ORDER BY id ASC`
	rows, err := tx.QueryContext(ctx, query, projectID, string(runJSON))
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	return scanFederationFoldEvents(rows)
}

func scanFederationFoldEvents(rows *sql.Rows) ([]db.FoldEvent, error) {
	defer func() { _ = rows.Close() }()
	var output []db.FoldEvent
	for rows.Next() {
		var event db.FoldEvent
		var issueUID, relatedIssueUID sql.NullString
		var payload, createdAt string
		if err := rows.Scan(&event.UID, &event.OriginInstanceUID, &event.ProjectUID,
			&issueUID, &relatedIssueUID, &event.Type, &event.Actor, &payload,
			&event.HLCPhysicalMS, &event.HLCCounter, &createdAt); err != nil {
			return nil, mapSQLError(err, nil)
		}
		if issueUID.Valid {
			event.IssueUID = issueUID.String
		}
		if relatedIssueUID.Valid {
			event.RelatedIssueUID = relatedIssueUID.String
		}
		event.Payload = jsontext.Value(payload)
		event.CreatedAt = createdAt
		output = append(output, event)
	}
	return feddb.FederationMoveBaselineEvents(output), mapSQLError(rows.Err(), nil)
}

// federationFoldEventsQuery builds the full-project fold query. PostgreSQL
// scans events once and checks both subqueries as hashed subplans, with or
// without statistics; TestFederationFoldEventsBudget guards that plan.
func federationFoldEventsQuery(projectID int64, eventTypes []string) (string, []any) {
	return federationFoldEventsQueryScoped(projectID, eventTypes, nil)
}

// federationFoldEventsQueryScoped builds either the full-project fold query
// (when issueScope is empty) or an issue-scoped fold query driven from
// materialized CTEs and idx_events_issue_uid_id so unrelated projects and
// untouched issues are not scanned.
//
// A recorded snapshot relocation joins the issue's history in both of its
// projects, as a retained move does. A project's snapshot stays out when, in fold
// order, a relocation took the issue away from that project before it and no
// accepted relocation brought the issue back in between: only that project's own
// pull may accept it. An issue with a retained move already joins every project's
// history through the moved clause, so this gate never applies to it.
func federationFoldEventsQueryScoped(projectID int64, eventTypes, issueScope []string) (string, []any) {
	if len(issueScope) > 0 {
		args := []any{projectID, issueScope}
		typeClause := ""
		if len(eventTypes) > 0 {
			args = append(args, eventTypes)
			typeClause = fmt.Sprintf(` AND e.type = ANY($%d::text[])`, len(args))
		}
		//nolint:gosec // Only fixed SQL and a positional parameter index enter the query; values stay bound.
		query := `WITH scope AS MATERIALIZED (
  SELECT DISTINCT uid FROM unnest($2::text[]) AS t(uid) WHERE uid <> ''
),
in_history AS MATERIALIZED (
  SELECT s.uid FROM scope s
  CROSS JOIN LATERAL (
    SELECT i.project_id FROM issues i
    WHERE i.uid = s.uid
    LIMIT 1
  ) hit
  WHERE hit.project_id = $1
  UNION
  SELECT s.uid FROM scope s
  CROSS JOIN LATERAL (
    SELECT 1 FROM events h
    WHERE h.issue_uid = s.uid AND h.project_id + 0 = $1
    LIMIT 1
  ) hit
),
moved_uids AS MATERIALIZED (
  SELECT h.uid FROM in_history h
  CROSS JOIN LATERAL (
    SELECT 1 FROM (
      SELECT m.type FROM events m
      WHERE m.issue_uid = h.uid
      OFFSET 0
    ) m
    WHERE m.type = 'issue.moved'
    LIMIT 1
  ) hit
),
reloc_resets AS MATERIALIZED (
  SELECT reset.issue_uid, reset.project_id AS reset_project_id, m.project_id AS snap_project_id,
         m.hlc_physical_ms, m.hlc_counter, m.origin_instance_uid, m.uid AS move_uid
  FROM in_history h
  CROSS JOIN LATERAL (
    SELECT reset.issue_uid, reset.project_id, reset.payload
    FROM (
      SELECT reset.issue_uid, reset.project_id, reset.payload, reset.type
      FROM events reset
      WHERE reset.issue_uid = h.uid
      OFFSET 0
    ) reset
    WHERE reset.type = 'sync.reset_required'
  ) reset
  JOIN events m ON m.uid = reset.payload::jsonb->>'move_event_uid' AND m.type = 'issue.snapshot'
  WHERE NOT EXISTS(SELECT 1 FROM moved_uids mu WHERE mu.uid = h.uid)
)
SELECT uid, origin_instance_uid, project_uid, issue_uid, related_issue_uid,
       type, actor, payload, hlc_physical_ms, hlc_counter, created_at
FROM (
  SELECT e.id, e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid,
         e.related_issue_uid, e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
  FROM events e JOIN projects p ON p.id = e.project_id
  WHERE e.project_id = $1 AND e.type LIKE 'project.%'` + typeClause + `
  UNION ALL
  SELECT e.id, e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid,
         e.related_issue_uid, e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
  FROM scope s
  CROSS JOIN LATERAL (
    SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, e.issue_uid,
           e.related_issue_uid, e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
    FROM events e
    WHERE e.issue_uid = s.uid AND e.project_id + 0 = $1 AND e.type NOT LIKE 'project.%'` + typeClause + `
    OFFSET 0
  ) e
  JOIN projects p ON p.id = e.project_id
  UNION ALL
  SELECT e.id, e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid,
         e.related_issue_uid, e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
  FROM in_history h
  CROSS JOIN LATERAL (
    SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, e.issue_uid,
           e.related_issue_uid, e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
    FROM events e
    WHERE e.issue_uid = h.uid AND e.project_id <> $1` + typeClause + `
    OFFSET 0
  ) e
  JOIN projects p ON p.id = e.project_id
  WHERE (EXISTS(SELECT 1 FROM moved_uids mu WHERE mu.uid = e.issue_uid)
      OR (EXISTS(SELECT 1 FROM reloc_resets rr WHERE rr.issue_uid = e.issue_uid AND (rr.snap_project_id = e.project_id OR rr.reset_project_id = e.project_id))
        AND NOT (e.type = 'issue.snapshot' AND EXISTS(SELECT 1 FROM reloc_resets rr
          WHERE rr.issue_uid = e.issue_uid AND rr.reset_project_id = e.project_id
            AND (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid COLLATE "C", e.uid COLLATE "C")
              > (rr.hlc_physical_ms, rr.hlc_counter, rr.origin_instance_uid COLLATE "C", rr.move_uid COLLATE "C")
            AND NOT EXISTS(SELECT 1 FROM reloc_resets back
              WHERE back.issue_uid = e.issue_uid AND back.snap_project_id = e.project_id
                AND (back.hlc_physical_ms, back.hlc_counter, back.origin_instance_uid COLLATE "C", back.move_uid COLLATE "C")
                  > (rr.hlc_physical_ms, rr.hlc_counter, rr.origin_instance_uid COLLATE "C", rr.move_uid COLLATE "C")
                AND (back.hlc_physical_ms, back.hlc_counter, back.origin_instance_uid COLLATE "C", back.move_uid COLLATE "C")
                  <= (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid COLLATE "C", e.uid COLLATE "C"))))))
) combined
ORDER BY id ASC`
		return query, args
	}
	return federationFoldEventsForProjectsQuery([]int64{projectID}, eventTypes, false)
}

// Keep document clocks and ownership for move baselines and author rewrites.
const linkHistoryPayload = `CASE
   WHEN e.type NOT IN ('issue.created','issue.snapshot') THEN e.payload
   WHEN COALESCE(e.payload::jsonb->'links','null'::jsonb) IN ('null'::jsonb,'[]'::jsonb) THEN '{}'
   ELSE jsonb_build_object('links', e.payload::jsonb->'links')::text
 END`

func federationFoldEventsForProjectsQuery(projectIDs []int64, eventTypes []string, linksOnly bool) (string, []any) {
	args := []any{projectIDs}
	typeClause := ""
	payload, order := "e.payload", " ORDER BY id ASC"
	if linksOnly {
		payload, order = linkHistoryPayload, "" // FoldEvents sorts by logical clock.
	}
	if len(eventTypes) > 0 {
		args = append(args, eventTypes)
		typeClause = fmt.Sprintf(` AND e.type = ANY($%d::text[])`, len(args))
	}
	//nolint:gosec // Only fixed SQL and a positional parameter index enter the query; values stay bound.
	query := `WITH target_projects AS MATERIALIZED (
  SELECT DISTINCT id FROM unnest($1::bigint[]) AS t(id)
),
moved_candidates AS MATERIALIZED (
  SELECT DISTINCT m.issue_uid AS uid
  FROM events m
  WHERE m.type = 'issue.moved' AND m.issue_uid IS NOT NULL
),
moved_uids AS MATERIALIZED (
  SELECT c.uid
  FROM moved_candidates c
  WHERE EXISTS(SELECT 1 FROM issues i WHERE i.uid = c.uid AND i.project_id IN (SELECT id FROM target_projects))
     OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid = c.uid AND h.project_id IN (SELECT id FROM target_projects))
),
reloc_resets AS MATERIALIZED (
  SELECT reset.issue_uid, reset.project_id AS reset_project_id, m.project_id AS snap_project_id,
         m.hlc_physical_ms, m.hlc_counter, m.origin_instance_uid, m.uid AS move_uid
  FROM events reset
  JOIN events m ON m.uid = reset.payload::jsonb->>'move_event_uid' AND m.type = 'issue.snapshot'
  WHERE reset.type = 'sync.reset_required'
    AND reset.issue_uid IS NOT NULL
    AND NOT EXISTS(SELECT 1 FROM moved_uids mu WHERE mu.uid = reset.issue_uid)
    AND (EXISTS(SELECT 1 FROM issues i WHERE i.uid = reset.issue_uid AND i.project_id IN (SELECT id FROM target_projects))
      OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid = reset.issue_uid AND h.project_id IN (SELECT id FROM target_projects)))
),
ext_uids AS MATERIALIZED (
  SELECT uid FROM moved_uids
  UNION
  SELECT issue_uid FROM reloc_resets
)
SELECT uid, origin_instance_uid, project_uid, issue_uid, related_issue_uid,
       type, actor, payload, hlc_physical_ms, hlc_counter, created_at
FROM (
  SELECT e.id, e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid,
         e.related_issue_uid, e.type, e.actor, ` + payload + ` AS payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
  FROM target_projects tp
  JOIN events e ON e.project_id = tp.id
  JOIN projects p ON p.id = e.project_id
  WHERE 1=1` + typeClause + `
  UNION ALL
  SELECT e.id, e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid,
         e.related_issue_uid, e.type, e.actor, ` + payload + ` AS payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
  FROM ext_uids u
  JOIN events e ON e.issue_uid = u.uid
  JOIN projects p ON p.id = e.project_id
  WHERE e.project_id NOT IN (SELECT id FROM target_projects)` + typeClause + `
    AND (EXISTS(SELECT 1 FROM moved_uids mu WHERE mu.uid = e.issue_uid)
      OR (EXISTS(SELECT 1 FROM reloc_resets rr WHERE rr.issue_uid = e.issue_uid AND (rr.snap_project_id = e.project_id OR rr.reset_project_id = e.project_id))
        AND NOT (e.type = 'issue.snapshot' AND EXISTS(SELECT 1 FROM reloc_resets rr
          WHERE rr.issue_uid = e.issue_uid AND rr.reset_project_id = e.project_id
            AND (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid COLLATE "C", e.uid COLLATE "C")
              > (rr.hlc_physical_ms, rr.hlc_counter, rr.origin_instance_uid COLLATE "C", rr.move_uid COLLATE "C")
            AND NOT EXISTS(SELECT 1 FROM reloc_resets back
              WHERE back.issue_uid = e.issue_uid AND back.snap_project_id = e.project_id
                AND (back.hlc_physical_ms, back.hlc_counter, back.origin_instance_uid COLLATE "C", back.move_uid COLLATE "C")
                  > (rr.hlc_physical_ms, rr.hlc_counter, rr.origin_instance_uid COLLATE "C", rr.move_uid COLLATE "C")
                AND (back.hlc_physical_ms, back.hlc_counter, back.origin_instance_uid COLLATE "C", back.move_uid COLLATE "C")
                  <= (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid COLLATE "C", e.uid COLLATE "C"))))))
) combined` + order
	return query, args
}

func federationGroupIssueIDs(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	currentProjectID int64,
	currentIssueIDs map[string]int64,
	currentIssueScope []string,
) (map[string]int64, error) {
	if len(projectIDs) == 0 {
		return map[string]int64{}, nil
	}
	placeholders, args := postgresIDPlaceholders(projectIDs, 1)
	//nolint:gosec // IN values use generated placeholders with separately bound integer IDs.
	query := `SELECT uid,id FROM issues WHERE project_id IN (` + placeholders + `)`
	if currentProjectID > 0 {
		if len(currentIssueScope) == 0 {
			query += fmt.Sprintf(` AND project_id<>$%d`, len(args)+1)
			args = append(args, currentProjectID)
		} else {
			// A scoped fold only replaces endpoint resolution inside its scope.
			// Untouched issues in this same project still resolve from persisted rows.
			query += fmt.Sprintf(` AND NOT (project_id=$%d AND uid = ANY($%d::text[]))`, len(args)+1, len(args)+2)
			args = append(args, currentProjectID, currentIssueScope)
		}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	output := map[string]int64{}
	for rows.Next() {
		var issueUID string
		var issueID int64
		if err := rows.Scan(&issueUID, &issueID); err != nil {
			return nil, mapSQLError(err, nil)
		}
		output[issueUID] = issueID
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	maps.Copy(output, currentIssueIDs)
	return output, nil
}

func federatedLinkRows(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
) (map[db.FoldLinkKey]federatedLinkRow, error) {
	if len(projectIDs) == 0 {
		return map[db.FoldLinkKey]federatedLinkRow{}, nil
	}
	fromPlaceholders, fromArgs := postgresIDPlaceholders(projectIDs, 1)
	toPlaceholders, toArgs := postgresIDPlaceholders(projectIDs, len(fromArgs)+1)
	args := append(fromArgs, toArgs...)
	//nolint:gosec // IN values use generated placeholders with separately bound integer IDs.
	rows, err := tx.QueryContext(ctx, `SELECT l.id,l.from_issue_id,l.to_issue_id,
l.from_issue_uid,l.to_issue_uid,l.type,l.author,l.created_at FROM links l
JOIN issues f ON f.id=l.from_issue_id JOIN issues t ON t.id=l.to_issue_id
WHERE f.project_id IN (`+fromPlaceholders+`) AND t.project_id IN (`+toPlaceholders+`)`, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	output := map[db.FoldLinkKey]federatedLinkRow{}
	for rows.Next() {
		var row federatedLinkRow
		if err := rows.Scan(&row.id, &row.fromID, &row.toID, &row.fromUID, &row.toUID,
			&row.typ, &row.author, &row.createdAt); err != nil {
			return nil, mapSQLError(err, nil)
		}
		output[row.key()] = row
	}
	return output, mapSQLError(rows.Err(), nil)
}

func removeFederatedBoundaryLinksBetweenProjectAndGroup(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	groupProjectIDs []int64,
) error {
	if len(groupProjectIDs) == 0 {
		return nil
	}
	placeholders, groupArgs := postgresIDPlaceholders(groupProjectIDs, 2)
	args := append([]any{projectID}, groupArgs...)
	//nolint:gosec // IN values use generated placeholders with separately bound integer IDs.
	rows, err := tx.QueryContext(ctx, `DELETE FROM links WHERE id IN (
SELECT l.id FROM links l JOIN issues f ON f.id=l.from_issue_id JOIN issues t ON t.id=l.to_issue_id
WHERE (f.project_id=$1 AND t.project_id IN (`+placeholders+`))
   OR (t.project_id=$1 AND f.project_id IN (`+placeholders+`)))
RETURNING from_issue_id, to_issue_id`, args...)
	if err != nil {
		return mapSQLError(err, nil)
	}
	var changedIssues []int64
	for rows.Next() {
		var fromID, toID int64
		if err := rows.Scan(&fromID, &toID); err != nil {
			_ = rows.Close()
			return mapSQLError(err, nil)
		}
		changedIssues = append(changedIssues, fromID, toID)
	}
	if err := rows.Close(); err != nil {
		return mapSQLError(err, nil)
	}
	if err := rows.Err(); err != nil {
		return mapSQLError(err, nil)
	}
	return bumpIssueRevisionsTx(ctx, tx, changedIssues)
}

func removeIncompatibleFederatedBoundaryLinks(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	compatibleProjectIDs []int64,
) error {
	compatible := make(map[int64]struct{}, len(compatibleProjectIDs))
	for _, id := range compatibleProjectIDs {
		compatible[id] = struct{}{}
	}
	rows, err := tx.QueryContext(ctx, `SELECT l.id, l.from_issue_id, l.to_issue_id,
CASE WHEN f.project_id=$1 THEN t.project_id ELSE f.project_id END AS peer_project_id
FROM links l JOIN issues f ON f.id=l.from_issue_id JOIN issues t ON t.id=l.to_issue_id
JOIN federation_bindings peer_binding ON peer_binding.project_id=CASE
WHEN f.project_id=$1 THEN t.project_id ELSE f.project_id END AND peer_binding.enabled=1
WHERE f.project_id<>t.project_id AND (f.project_id=$1 OR t.project_id=$1)`, projectID)
	if err != nil {
		return mapSQLError(err, nil)
	}
	var stale []int64
	var changedIssues []int64
	for rows.Next() {
		var linkID, fromID, toID, peerProjectID int64
		if err := rows.Scan(&linkID, &fromID, &toID, &peerProjectID); err != nil {
			_ = rows.Close()
			return mapSQLError(err, nil)
		}
		if _, ok := compatible[peerProjectID]; !ok {
			stale = append(stale, linkID)
			changedIssues = append(changedIssues, fromID, toID)
		}
	}
	if err := rows.Close(); err != nil {
		return mapSQLError(err, nil)
	}
	if err := rows.Err(); err != nil {
		return mapSQLError(err, nil)
	}
	for _, linkID := range stale {
		if _, err := tx.ExecContext(ctx, `DELETE FROM links WHERE id=$1`, linkID); err != nil {
			return mapSQLError(err, nil)
		}
	}
	return bumpIssueRevisionsTx(ctx, tx, changedIssues)
}

func validateFederatedParentGraph(desired map[db.FoldLinkKey]federatedLinkRow) error {
	parents := map[string]string{}
	for key := range desired {
		if key.Type != "parent" {
			continue
		}
		if existing, ok := parents[key.FromUID]; ok && existing != key.ToUID {
			return fmt.Errorf("%w: issue %s has multiple parents", db.ErrFederationIngestValidation, key.FromUID)
		}
		parents[key.FromUID] = key.ToUID
	}
	for childUID := range parents {
		current := childUID
		seen := map[string]struct{}{}
		for depth := range db.MaxParentDepth {
			if _, ok := seen[current]; ok {
				return fmt.Errorf("%w: %w", db.ErrFederationIngestValidation, db.ErrParentCycle)
			}
			seen[current] = struct{}{}
			parentUID, ok := parents[current]
			if !ok {
				break
			}
			current = parentUID
			if depth == db.MaxParentDepth-1 {
				return fmt.Errorf("%w: parent chain exceeds depth limit %d",
					db.ErrFederationIngestValidation, db.MaxParentDepth)
			}
		}
	}
	return nil
}

func postgresIDPlaceholders(ids []int64, start int) (string, []any) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for index, id := range ids {
		placeholders[index] = fmt.Sprintf("$%d", start+index)
		args[index] = id
	}
	return strings.Join(placeholders, ","), args
}

func nonEmptyFederationAuthor(author string) string {
	if strings.TrimSpace(author) != "" {
		return author
	}
	return "federation"
}
