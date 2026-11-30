package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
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
	issueIDs, err := federationGroupIssueIDs(ctx, tx, m.groupProjectIDs, m.projectID, currentIssueIDs)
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
	for _, projectID := range m.groupProjectIDs {
		projectEvents, err := m.foldLinkEvents(ctx, tx, projectID)
		if err != nil {
			return db.FoldProjection{}, err
		}
		events = append(events, projectEvents...)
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

func (m *federatedMaterialization) foldLinkEvents(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
) ([]db.FoldEvent, error) {
	if cached, ok := m.events[projectID]; ok {
		linkEvents := make([]db.FoldEvent, 0, len(cached))
		for _, event := range cached {
			if db.FederationEventAffectsLinks(event.Type) {
				linkEvents = append(linkEvents, event)
			}
		}
		return linkEvents, nil
	}
	if m.observeFold != nil {
		m.observeFold(projectID)
	}
	// Only Links is read from the group projection. Preserve the existing
	// link-affecting event filter for sibling projects instead of expanding a
	// materialization to every event payload in every linked project.
	events, err := federationFoldEventsOfTypes(
		ctx, tx, projectID, db.FederationLinkAffectingEventTypes(),
	)
	if err != nil {
		return nil, err
	}
	m.events[projectID] = events
	return events, nil
}

func federationFoldEvents(ctx context.Context, tx *sql.Tx, projectID int64) ([]db.FoldEvent, error) {
	return federationFoldEventsOfTypes(ctx, tx, projectID, nil)
}

// federationFoldEventsOfTypes lists a project's fold events in event order,
// limited to eventTypes when it is non-empty. Restricting the types keeps the
// payload of every irrelevant event out of the query and out of the fold, which
// matters because the caller may run this across a whole binding group.
func federationFoldEventsOfTypes(
	ctx context.Context,
	tx *sql.Tx,
	projectID int64,
	eventTypes []string,
) ([]db.FoldEvent, error) {
	query, args := federationFoldEventsQuery(projectID, eventTypes)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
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
	return db.FederationMoveBaselineEvents(output), mapSQLError(rows.Err(), nil)
}

// federationFoldEventsQuery builds the fold query. PostgreSQL scans events once
// and checks both subqueries as hashed subplans, with or without statistics;
// TestFederationFoldEventsBudget guards that plan.
//
// A recorded snapshot relocation joins the issue's history in both of its
// projects, as a retained move does. A project's snapshot stays out when, in fold
// order, a relocation took the issue away from that project before it and no
// accepted relocation brought the issue back in between: only that project's own
// pull may accept it. An issue with a retained move already joins every project's
// history through the moved clause, so this gate never applies to it.
func federationFoldEventsQuery(projectID int64, eventTypes []string) (string, []any) {
	query := `SELECT e.uid,e.origin_instance_uid,p.uid,e.issue_uid,
e.related_issue_uid,e.type,e.actor,e.payload,e.hlc_physical_ms,e.hlc_counter,e.created_at
FROM events e JOIN projects p ON p.id=e.project_id WHERE (e.project_id=$1 OR (e.issue_uid IN (
   SELECT h.issue_uid FROM events h WHERE h.project_id=$1
   UNION SELECT uid FROM issues WHERE project_id=$1)
 AND (EXISTS(SELECT 1 FROM events m WHERE m.type='issue.moved' AND m.issue_uid = e.issue_uid)
 OR ((e.issue_uid, e.project_id) IN (SELECT reset.issue_uid, m.project_id FROM events reset
 JOIN events m ON m.uid = reset.payload::jsonb->>'move_event_uid' AND m.type='issue.snapshot'
 WHERE reset.type='sync.reset_required' AND reset.issue_uid IS NOT NULL
 UNION ALL SELECT reset.issue_uid, reset.project_id FROM events reset
 JOIN events m ON m.uid = reset.payload::jsonb->>'move_event_uid' AND m.type='issue.snapshot'
 WHERE reset.type='sync.reset_required' AND reset.issue_uid IS NOT NULL)
 AND NOT (e.type='issue.snapshot' AND EXISTS(SELECT 1 FROM events reset
 JOIN events m ON m.uid = reset.payload::jsonb->>'move_event_uid' AND m.type='issue.snapshot'
 WHERE reset.type='sync.reset_required' AND reset.issue_uid=e.issue_uid AND reset.project_id=e.project_id
 AND (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid COLLATE "C", e.uid COLLATE "C")
   > (m.hlc_physical_ms, m.hlc_counter, m.origin_instance_uid COLLATE "C", m.uid COLLATE "C")
 AND NOT EXISTS(SELECT 1 FROM events back
 JOIN events bm ON bm.uid = back.payload::jsonb->>'move_event_uid' AND bm.type='issue.snapshot'
 WHERE back.type='sync.reset_required' AND back.issue_uid=e.issue_uid AND bm.project_id=e.project_id
 AND (bm.hlc_physical_ms, bm.hlc_counter, bm.origin_instance_uid COLLATE "C", bm.uid COLLATE "C")
   > (m.hlc_physical_ms, m.hlc_counter, m.origin_instance_uid COLLATE "C", m.uid COLLATE "C")
 AND (bm.hlc_physical_ms, bm.hlc_counter, bm.origin_instance_uid COLLATE "C", bm.uid COLLATE "C")
   <= (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid COLLATE "C", e.uid COLLATE "C"))))))))`
	args := []any{projectID}
	if len(eventTypes) > 0 {
		placeholders := make([]string, 0, len(eventTypes))
		for i, eventType := range eventTypes {
			placeholders = append(placeholders, fmt.Sprintf("$%d", i+2))
			args = append(args, eventType)
		}
		//nolint:gosec // G202: generated $N placeholders only; values are bound separately.
		query += " AND e.type IN (" + strings.Join(placeholders, ",") + ")"
	}
	return query + " ORDER BY e.id ASC", args
}

func federationGroupIssueIDs(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	currentProjectID int64,
	currentIssueIDs map[string]int64,
) (map[string]int64, error) {
	if len(projectIDs) == 0 {
		return map[string]int64{}, nil
	}
	placeholders, args := postgresIDPlaceholders(projectIDs, 1)
	//nolint:gosec // IN values use generated placeholders with separately bound integer IDs.
	query := `SELECT uid,id FROM issues WHERE project_id IN (` + placeholders + `)`
	if currentProjectID > 0 {
		query += fmt.Sprintf(` AND project_id<>$%d`, len(args)+1)
		args = append(args, currentProjectID)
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
