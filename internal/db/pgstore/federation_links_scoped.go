package pgstore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

func scanFederationFoldEventsRaw(rows *sql.Rows) ([]db.FoldEvent, error) {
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
	return output, mapSQLError(rows.Err(), nil)
}

func deduplicateFoldEvents(events []db.FoldEvent) []db.FoldEvent {
	if len(events) <= 1 {
		return events
	}
	seen := make(map[string]struct{}, len(events))
	out := make([]db.FoldEvent, 0, len(events))
	for _, ev := range events {
		if ev.UID != "" {
			if _, ok := seen[ev.UID]; ok {
				continue
			}
			seen[ev.UID] = struct{}{}
		}
		out = append(out, ev)
	}
	return out
}

// pgScopedLinkBaselineUIDChunkSize bounds each baseline IN/ANY probe.
const pgScopedLinkBaselineUIDChunkSize = 256

func federationScopedLinkEventsByUIDsQuery(projectIDs []int64, uids []string) (string, []any) {
	query := `WITH target_projects AS MATERIALIZED (
  SELECT DISTINCT id FROM unnest($1::bigint[]) AS t(id)
),
query_uids AS MATERIALIZED (
  SELECT DISTINCT uid FROM unnest($2::text[]) AS t(uid) WHERE uid <> ''
),
cand_events AS MATERIALIZED (
  SELECT DISTINCT ON (e.id)
         e.id, e.uid, e.origin_instance_uid, e.project_id, e.issue_uid,
         e.related_issue_uid, e.type, e.actor,
         CASE
           WHEN e.type NOT IN ('issue.created','issue.snapshot') THEN e.payload
           WHEN COALESCE(e.payload::jsonb->'links','null'::jsonb) IN ('null'::jsonb,'[]'::jsonb) THEN '{}'
           ELSE jsonb_build_object('links', e.payload::jsonb->'links')::text
         END AS payload,
         e.hlc_physical_ms, e.hlc_counter, e.created_at
  FROM query_uids q
  CROSS JOIN LATERAL (
    SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, e.issue_uid,
           e.related_issue_uid, e.type, e.actor, e.payload,
           e.hlc_physical_ms, e.hlc_counter, e.created_at
    FROM events e
    WHERE e.type IN ('issue.linked','issue.unlinked','issue.links_changed','issue.created','issue.snapshot','issue.moved')
      AND cardinality(kata_event_link_uids(e.type, e.issue_uid, e.payload)) > 0
      AND kata_event_link_uids(e.type, e.issue_uid, e.payload) @> ARRAY[q.uid]
  ) e
  ORDER BY e.id
),
ext_candidates AS MATERIALIZED (
  SELECT DISTINCT c.issue_uid AS uid
  FROM cand_events c
  WHERE c.project_id NOT IN (SELECT id FROM target_projects)
    AND c.issue_uid IS NOT NULL
),
ext_in_history AS MATERIALIZED (
  SELECT ec.uid
  FROM ext_candidates ec
  CROSS JOIN LATERAL (
    SELECT i.project_id FROM issues i
    WHERE i.uid = ec.uid
    LIMIT 1
  ) hit
  WHERE hit.project_id = ANY($1::bigint[])
  UNION
  SELECT ec.uid
  FROM ext_candidates ec
  CROSS JOIN LATERAL (
    SELECT 1 FROM events h
    WHERE h.issue_uid = ec.uid AND h.project_id + 0 = ANY($1::bigint[])
    LIMIT 1
  ) hit
),
moved_uids AS MATERIALIZED (
  SELECT h.uid
  FROM ext_in_history h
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
  FROM ext_in_history h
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
SELECT c.uid, c.origin_instance_uid, p.uid AS project_uid, c.issue_uid,
       c.related_issue_uid, c.type, c.actor, c.payload,
       c.hlc_physical_ms, c.hlc_counter, c.created_at
FROM cand_events c
JOIN projects p ON p.id = c.project_id
WHERE c.project_id IN (SELECT id FROM target_projects)
   OR (EXISTS(SELECT 1 FROM moved_uids mu WHERE mu.uid = c.issue_uid)
     OR (EXISTS(SELECT 1 FROM reloc_resets rr WHERE rr.issue_uid = c.issue_uid AND (rr.snap_project_id = c.project_id OR rr.reset_project_id = c.project_id))
       AND NOT (c.type = 'issue.snapshot' AND EXISTS(SELECT 1 FROM reloc_resets rr
         WHERE rr.issue_uid = c.issue_uid AND rr.reset_project_id = c.project_id
           AND (c.hlc_physical_ms, c.hlc_counter, c.origin_instance_uid COLLATE "C", c.uid COLLATE "C")
             > (rr.hlc_physical_ms, rr.hlc_counter, rr.origin_instance_uid COLLATE "C", rr.move_uid COLLATE "C")
           AND NOT EXISTS(SELECT 1 FROM reloc_resets back
             WHERE back.issue_uid = c.issue_uid AND back.snap_project_id = c.project_id
               AND (back.hlc_physical_ms, back.hlc_counter, back.origin_instance_uid COLLATE "C", back.move_uid COLLATE "C")
                 > (rr.hlc_physical_ms, rr.hlc_counter, rr.origin_instance_uid COLLATE "C", rr.move_uid COLLATE "C")
               AND (back.hlc_physical_ms, back.hlc_counter, back.origin_instance_uid COLLATE "C", back.move_uid COLLATE "C")
                 <= (c.hlc_physical_ms, c.hlc_counter, c.origin_instance_uid COLLATE "C", c.uid COLLATE "C"))))))`
	return query, []any{projectIDs, uids}
}

type scopedLinkEventFetchObserverKey struct{}

func federationScopedLinkEventsByUIDs(ctx context.Context, tx *sql.Tx, projectIDs []int64, uids []string) ([]db.FoldEvent, error) {
	if len(projectIDs) == 0 || len(uids) == 0 {
		return nil, nil
	}
	query, args := federationScopedLinkEventsByUIDsQuery(projectIDs, uids)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	events, err := scanFederationFoldEventsRaw(rows)
	if err != nil {
		return nil, err
	}
	if observe, _ := ctx.Value(scopedLinkEventFetchObserverKey{}).(func([]string, int)); observe != nil {
		observe(uids, len(events))
	}
	return events, nil
}

func federationScopedLinkBaselineEventsQuery(projectIDs []int64, uids []string) (string, []any) {
	query := `WITH target_projects AS MATERIALIZED (
  SELECT DISTINCT id FROM unnest($1::bigint[]) AS t(id)
),
scope AS MATERIALIZED (
  SELECT DISTINCT uid FROM unnest($2::text[]) AS t(uid) WHERE uid <> ''
),
in_history AS MATERIALIZED (
  SELECT s.uid
  FROM scope s
  CROSS JOIN LATERAL (
    SELECT i.project_id FROM issues i
    WHERE i.uid = s.uid
    LIMIT 1
  ) hit
  WHERE hit.project_id = ANY($1::bigint[])
  UNION
  SELECT s.uid
  FROM scope s
  CROSS JOIN LATERAL (
    SELECT 1 FROM events h
    WHERE h.issue_uid = s.uid AND h.project_id + 0 = ANY($1::bigint[])
    LIMIT 1
  ) hit
),
moved_uids AS MATERIALIZED (
  SELECT h.uid
  FROM in_history h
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
SELECT e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid,
       e.related_issue_uid, e.type, e.actor,
       CASE
         WHEN e.type NOT IN ('issue.created','issue.snapshot') THEN e.payload
         WHEN COALESCE(e.payload::jsonb->'links','null'::jsonb) IN ('null'::jsonb,'[]'::jsonb) THEN '{}'
         ELSE jsonb_build_object('links', e.payload::jsonb->'links')::text
       END AS payload,
       e.hlc_physical_ms, e.hlc_counter, e.created_at
FROM scope s
CROSS JOIN LATERAL (
  SELECT e.uid, e.origin_instance_uid, e.project_id, e.issue_uid,
         e.related_issue_uid, e.type, e.actor, e.payload,
         e.hlc_physical_ms, e.hlc_counter, e.created_at
  FROM events e
  WHERE e.issue_uid = s.uid
    AND e.type IN ('issue.created', 'issue.snapshot', 'issue.moved')
  OFFSET 0
) e
JOIN projects p ON p.id = e.project_id
WHERE (e.project_id IN (SELECT id FROM target_projects)
    OR EXISTS(SELECT 1 FROM moved_uids mu WHERE mu.uid = e.issue_uid)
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
                <= (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid COLLATE "C", e.uid COLLATE "C"))))))`
	return query, []any{projectIDs, uids}
}

func federationScopedLinkBaselineEvents(ctx context.Context, tx *sql.Tx, projectIDs []int64, uids []string) ([]db.FoldEvent, error) {
	if len(projectIDs) == 0 || len(uids) == 0 {
		return nil, nil
	}
	var all []db.FoldEvent
	for chunk := range slices.Chunk(uids, pgScopedLinkBaselineUIDChunkSize) {
		query, args := federationScopedLinkBaselineEventsQuery(projectIDs, chunk)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, mapSQLError(err, nil)
		}
		batch, err := scanFederationFoldEventsRaw(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, batch...)
	}
	return deduplicateFoldEvents(all), nil
}

func federationGroupAuthorRewriteEventsQuery(projectIDs []int64) (string, []any) {
	query := `WITH target_projects AS MATERIALIZED (
  SELECT DISTINCT id FROM unnest($1::bigint[]) AS t(id)
)
SELECT e.uid, e.origin_instance_uid, p.uid AS project_uid, e.issue_uid,
       e.related_issue_uid, e.type, e.actor, e.payload,
       e.hlc_physical_ms, e.hlc_counter, e.created_at
FROM target_projects tp
JOIN events e ON e.project_id = tp.id
JOIN projects p ON p.id = e.project_id
WHERE e.type LIKE 'project.%' AND e.type = 'project.author_rewritten'`
	return query, []any{projectIDs}
}

func federationGroupAuthorRewriteEvents(ctx context.Context, tx *sql.Tx, projectIDs []int64) ([]db.FoldEvent, error) {
	if len(projectIDs) == 0 {
		return nil, nil
	}
	query, args := federationGroupAuthorRewriteEventsQuery(projectIDs)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	return scanFederationFoldEventsRaw(rows)
}

func loadRelayOriginClassifierForEvents(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	events []db.FoldEvent,
) (relayOriginClassifier, error) {
	c := relayOriginClassifier{relaySpokes: map[string]struct{}{}, receipts: map[string]struct{}{}}
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&c.instanceUID); err != nil {
		return c, mapSQLError(err, nil)
	}
	spokeRows, err := tx.QueryContext(ctx, `
		SELECT p.uid
		  FROM projects p JOIN federation_bindings b ON b.project_id=p.id
		 WHERE p.id = ANY($1::bigint[]) AND b.role=$2 AND b.relay_config IS NOT NULL`,
		projectIDs, string(db.FederationRoleSpoke))
	if err != nil {
		return c, mapSQLError(err, nil)
	}
	if err := scanRelayClassifierKeys(spokeRows, c.relaySpokes, 1); err != nil {
		return c, mapSQLError(err, nil)
	}

	type receiptKey struct{ projectUID, eventUID string }
	seen := map[receiptKey]struct{}{}
	var projectUIDs, eventUIDs []string
	for _, ev := range events {
		if ev.OriginInstanceUID == c.instanceUID || ev.ProjectUID == "" || ev.UID == "" {
			continue
		}
		if _, isSpoke := c.relaySpokes[ev.ProjectUID]; isSpoke {
			continue
		}
		k := receiptKey{ev.ProjectUID, ev.UID}
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			projectUIDs = append(projectUIDs, ev.ProjectUID)
			eventUIDs = append(eventUIDs, ev.UID)
		}
	}
	if len(eventUIDs) == 0 {
		return c, nil
	}
	receiptRows, err := tx.QueryContext(ctx, `
		SELECT r.project_uid, r.event_uid
		  FROM unnest($1::text[], $2::text[]) AS t(project_uid, event_uid)
		  JOIN federation_event_provenance r
		    ON r.project_uid = t.project_uid
		   AND r.event_uid = t.event_uid
		 WHERE r.receipt::jsonb->>'ingress_instance_uid' <> $3`,
		projectUIDs, eventUIDs, c.instanceUID)
	if err != nil {
		return c, mapSQLError(err, nil)
	}
	if err := scanRelayClassifierKeys(receiptRows, c.receipts, 2); err != nil {
		return c, mapSQLError(err, nil)
	}
	return c, nil
}

func filterRelayCrossProjectLinkEventsScoped(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	events []db.FoldEvent,
) ([]db.FoldEvent, error) {
	if len(projectIDs) == 0 || len(events) == 0 {
		return events, nil
	}
	classifier, err := loadRelayOriginClassifierForEvents(ctx, tx, projectIDs, events)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(events, classifier.relaySourced) {
		return events, nil
	}
	issueProjects, err := relayLinkEndpointProjects(ctx, tx, events)
	if err != nil {
		return nil, err
	}
	filtered := make([]db.FoldEvent, 0, len(events))
	for _, event := range events {
		if !classifier.relaySourced(event) {
			filtered = append(filtered, event)
			continue
		}
		pin, err := rootPinTx(ctx, tx, event.ProjectUID, "")
		if err != nil && !errors.Is(err, db.ErrNotFound) {
			return nil, err
		}
		rootOrigin := err == nil && pin.AuthorityUID == event.OriginInstanceUID
		var lookupErr error
		shared := map[string]bool{}
		crosses := func(uid string) bool {
			if lookupErr != nil {
				return true
			}
			peer := issueProjects[uid]
			if peer == "" || peer == event.ProjectUID {
				return false
			}
			if !rootOrigin {
				return true
			}
			allowed, ok := shared[peer]
			if !ok {
				allowed, lookupErr = relayFoldPeerAllowed(ctx, tx, event.ProjectUID, peer)
				shared[peer] = allowed
			}
			return !allowed
		}
		stripped, keep, err := db.StripCrossProjectLinkAdditions(event, crosses)
		if err != nil {
			return nil, err
		}
		if lookupErr != nil {
			return nil, lookupErr
		}
		if keep {
			filtered = append(filtered, stripped)
		}
	}
	return filtered, nil
}

func foldScopedFederatedLinks(
	ctx context.Context,
	tx *sql.Tx,
	groupProjectIDs []int64,
	plan *feddb.ScopedLinkPlan,
) (db.FoldProjection, error) {
	empty := db.FoldProjection{Links: map[db.FoldLinkKey]db.FoldElementState{}}
	if len(groupProjectIDs) == 0 || plan == nil || plan.Empty() {
		return empty, nil
	}
	round1UIDs := plan.Round1QueryUIDs()
	var raw []db.FoldEvent
	if len(round1UIDs) > 0 {
		fetched, err := federationScopedLinkEventsByUIDs(ctx, tx, groupProjectIDs, round1UIDs)
		if err != nil {
			return db.FoldProjection{}, err
		}
		raw = append(raw, fetched...)
	}
	extraChildren := plan.ExpandParentChildren(raw)
	if len(extraChildren) > 0 {
		fetched, err := federationScopedLinkEventsByUIDs(ctx, tx, groupProjectIDs, extraChildren)
		if err != nil {
			return db.FoldProjection{}, err
		}
		raw = append(raw, fetched...)
	}
	if len(raw) == 0 {
		return empty, nil
	}

	authorRewrites, err := federationGroupAuthorRewriteEvents(ctx, tx, groupProjectIDs)
	if err != nil {
		return db.FoldProjection{}, err
	}

	baselineSet := map[string]struct{}{}
	for _, ev := range raw {
		if ev.IssueUID != "" {
			baselineSet[ev.IssueUID] = struct{}{}
		}
		if len(authorRewrites) > 0 {
			for _, edge := range db.EventLinkEdges(ev.Type, ev.IssueUID, ev.Payload) {
				if plan.CoversEdge(edge) && edge.FromUID != "" {
					baselineSet[edge.FromUID] = struct{}{}
				}
			}
		}
	}
	if len(baselineSet) > 0 {
		baselines, err := federationScopedLinkBaselineEvents(ctx, tx, groupProjectIDs, slices.Sorted(maps.Keys(baselineSet)))
		if err != nil {
			return db.FoldProjection{}, err
		}
		raw = append(raw, baselines...)
	}
	raw = append(raw, authorRewrites...)

	events := deduplicateFoldEvents(raw)
	events = feddb.FederationMoveBaselineEvents(events)

	events, err = filterRelayCrossProjectLinkEventsScoped(ctx, tx, groupProjectIDs, events)
	if err != nil {
		return db.FoldProjection{}, err
	}

	projection := db.FoldEvents(events)
	for key := range projection.Links {
		if !plan.CoversEdge(key) {
			delete(projection.Links, key)
		}
	}
	return projection, nil
}

func federationGroupIssueIDsScoped(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	currentProjectID int64,
	currentIssueIDs map[string]int64,
	currentIssueScope []string,
	uids []string,
) (map[string]int64, error) {
	out := map[string]int64{}
	if len(projectIDs) == 0 || len(uids) == 0 {
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT uid, id, project_id
		  FROM issues
		 WHERE uid = ANY($1::text[])
		   AND project_id = ANY($2::bigint[])`,
		uids, projectIDs)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	scopeSet := make(map[string]struct{}, len(currentIssueScope))
	for _, uid := range currentIssueScope {
		scopeSet[uid] = struct{}{}
	}
	for rows.Next() {
		var uid string
		var issueID, projectID int64
		if err := rows.Scan(&uid, &issueID, &projectID); err != nil {
			return nil, mapSQLError(err, nil)
		}
		_, inScope := scopeSet[uid]
		if projectID == currentProjectID && (len(scopeSet) == 0 || inScope) {
			if currentIssueID, ok := currentIssueIDs[uid]; ok {
				out[uid] = currentIssueID
			}
			continue
		}
		out[uid] = issueID
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	for _, uid := range uids {
		if id, ok := currentIssueIDs[uid]; ok {
			out[uid] = id
		}
	}
	return out, nil
}

type scopedExistingLinksResult struct {
	existing      map[db.FoldLinkKey]federatedLinkRow
	knownParents  map[string]string
	knownChildren map[string][]string
}

func federatedScopedLinksAndNeighbors(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	plan *feddb.ScopedLinkPlan,
	newParentTargets []string,
	newParentChildren []string,
) (scopedExistingLinksResult, error) {
	res := scopedExistingLinksResult{
		existing:      map[db.FoldLinkKey]federatedLinkRow{},
		knownParents:  map[string]string{},
		knownChildren: map[string][]string{},
	}
	if len(projectIDs) == 0 || plan == nil || plan.Empty() {
		return res, nil
	}

	fullUIDs := plan.FullScopeUIDs()
	parentFromSet := map[string]struct{}{}
	for uid := range plan.ParentChildren {
		if _, inFull := plan.FullScope[uid]; !inFull {
			parentFromSet[uid] = struct{}{}
		}
	}
	for _, uid := range newParentTargets {
		if uid != "" {
			if _, inFull := plan.FullScope[uid]; !inFull {
				parentFromSet[uid] = struct{}{}
			}
		}
	}
	parentFromUIDs := slices.Sorted(maps.Keys(parentFromSet))

	parentToSet := map[string]struct{}{}
	for _, uid := range newParentChildren {
		if uid != "" {
			if _, inFull := plan.FullScope[uid]; !inFull {
				parentToSet[uid] = struct{}{}
			}
		}
	}
	parentToUIDs := slices.Sorted(maps.Keys(parentToSet))

	edgeQueryUIDs := plan.EdgeQueryUIDList()

	for _, uid := range fullUIDs {
		res.knownParents[uid] = ""
		res.knownChildren[uid] = nil
	}
	for _, uid := range parentFromUIDs {
		res.knownParents[uid] = ""
	}
	for _, uid := range parentToUIDs {
		res.knownChildren[uid] = nil
	}

	args := []any{projectIDs}
	var branches []string
	addArg := func(uids []string) int {
		args = append(args, uids)
		return len(args)
	}
	if len(fullUIDs) > 0 {
		idx := addArg(fullUIDs)
		branches = append(branches,
			fmt.Sprintf(`SELECT l.id FROM links l WHERE l.from_issue_uid = ANY($%d::text[])`, idx),
			fmt.Sprintf(`SELECT l.id FROM links l WHERE l.to_issue_uid = ANY($%d::text[])`, idx),
		)
	}
	if len(parentFromUIDs) > 0 {
		idx := addArg(parentFromUIDs)
		branches = append(branches,
			fmt.Sprintf(`SELECT l.id FROM links l WHERE l.from_issue_uid = ANY($%d::text[]) AND l.type = 'parent'`, idx),
		)
	}
	if len(parentToUIDs) > 0 {
		idx := addArg(parentToUIDs)
		branches = append(branches,
			fmt.Sprintf(`SELECT l.id FROM links l WHERE l.to_issue_uid = ANY($%d::text[]) AND l.type = 'parent'`, idx),
		)
	}
	if len(edgeQueryUIDs) > 0 {
		idx := addArg(edgeQueryUIDs)
		branches = append(branches,
			fmt.Sprintf(`SELECT l.id FROM links l WHERE l.from_issue_uid = ANY($%d::text[])`, idx),
			fmt.Sprintf(`SELECT l.id FROM links l WHERE l.to_issue_uid = ANY($%d::text[])`, idx),
		)
	}
	if len(branches) == 0 {
		return res, nil
	}

	//nolint:gosec // G202: only fixed SQL clauses and bound parameter indices enter the query.
	query := `
WITH link_ids AS (
  ` + strings.Join(branches, "\n  UNION\n  ") + `
)
SELECT l.id, l.from_issue_id, l.to_issue_id, l.from_issue_uid, l.to_issue_uid, l.type, l.author, l.created_at
  FROM link_ids lid
  JOIN links l ON l.id = lid.id
  JOIN issues f ON f.id = l.from_issue_id
  JOIN issues t ON t.id = l.to_issue_id
 WHERE f.project_id = ANY($1::bigint[])
   AND t.project_id = ANY($1::bigint[])`

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return scopedExistingLinksResult{}, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row federatedLinkRow
		if err := rows.Scan(&row.id, &row.fromID, &row.toID, &row.fromUID, &row.toUID, &row.typ, &row.author, &row.createdAt); err != nil {
			return scopedExistingLinksResult{}, mapSQLError(err, nil)
		}
		key := row.key()
		if plan.CoversEdge(key) {
			res.existing[key] = row
		}
		if row.typ == "parent" {
			if _, ok := res.knownParents[row.fromUID]; ok {
				res.knownParents[row.fromUID] = row.toUID
			}
			if _, ok := res.knownChildren[row.toUID]; ok {
				res.knownChildren[row.toUID] = append(res.knownChildren[row.toUID], row.fromUID)
			}
		}
	}
	return res, mapSQLError(rows.Err(), nil)
}

func fetchFederatedGroupParents(ctx context.Context, tx *sql.Tx, projectIDs []int64, childUIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(projectIDs) == 0 || len(childUIDs) == 0 {
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, `
SELECT l.from_issue_uid, l.to_issue_uid
  FROM links l
  JOIN issues f ON f.id = l.from_issue_id
  JOIN issues t ON t.id = l.to_issue_id
 WHERE l.from_issue_uid = ANY($2::text[])
   AND l.type = 'parent'
   AND f.project_id = ANY($1::bigint[])
   AND t.project_id = ANY($1::bigint[])`,
		projectIDs, childUIDs)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, mapSQLError(err, nil)
		}
		out[child] = parent
	}
	return out, mapSQLError(rows.Err(), nil)
}

func fetchFederatedGroupChildren(ctx context.Context, tx *sql.Tx, projectIDs []int64, parentUIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(projectIDs) == 0 || len(parentUIDs) == 0 {
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, `
SELECT l.to_issue_uid, l.from_issue_uid
  FROM links l
  JOIN issues f ON f.id = l.from_issue_id
  JOIN issues t ON t.id = l.to_issue_id
 WHERE l.to_issue_uid = ANY($2::text[])
   AND l.type = 'parent'
   AND f.project_id = ANY($1::bigint[])
   AND t.project_id = ANY($1::bigint[])`,
		projectIDs, parentUIDs)
	if err != nil {
		return nil, mapSQLError(err, nil)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var parent, child string
		if err := rows.Scan(&parent, &child); err != nil {
			return nil, mapSQLError(err, nil)
		}
		out[parent] = append(out[parent], child)
	}
	return out, mapSQLError(rows.Err(), nil)
}

func reconcileFederatedLinkGroupScopedPlan(
	ctx context.Context,
	tx *sql.Tx,
	m *federatedMaterialization,
	currentIssueIDs map[string]int64,
	plan *feddb.ScopedLinkPlan,
) error {
	if plan == nil || plan.Empty() {
		return nil
	}
	projection, err := foldScopedFederatedLinks(ctx, tx, m.groupProjectIDs, plan)
	if err != nil {
		return err
	}
	endpointSet := map[string]struct{}{}
	for key, state := range projection.Links {
		if !state.Present {
			continue
		}
		endpointSet[key.FromUID] = struct{}{}
		endpointSet[key.ToUID] = struct{}{}
	}
	issueIDs, err := federationGroupIssueIDsScoped(ctx, tx, m.groupProjectIDs, m.projectID, currentIssueIDs, m.issueScope, slices.Sorted(maps.Keys(endpointSet)))
	if err != nil {
		return err
	}

	desired := map[db.FoldLinkKey]federatedLinkRow{}
	var desiredKeys []db.FoldLinkKey
	var newParentTargets, newParentChildren []string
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
		desiredKeys = append(desiredKeys, key)
		if key.Type == "parent" {
			newParentChildren = append(newParentChildren, key.FromUID)
			newParentTargets = append(newParentTargets, key.ToUID)
		}
	}

	loaded, err := federatedScopedLinksAndNeighbors(ctx, tx, m.groupProjectIDs, plan, newParentTargets, newParentChildren)
	if err != nil {
		return err
	}
	existingKeys := make([]db.FoldLinkKey, 0, len(loaded.existing))
	for key := range loaded.existing {
		existingKeys = append(existingKeys, key)
	}
	if err := feddb.ValidateScopedFederatedParentGraph(feddb.ScopedParentGraphInput{
		Plan:          plan,
		Desired:       desiredKeys,
		Existing:      existingKeys,
		KnownParents:  loaded.knownParents,
		KnownChildren: loaded.knownChildren,
		FetchParents: func(uids []string) (map[string]string, error) {
			return fetchFederatedGroupParents(ctx, tx, m.groupProjectIDs, uids)
		},
		FetchChildren: func(uids []string) (map[string][]string, error) {
			return fetchFederatedGroupChildren(ctx, tx, m.groupProjectIDs, uids)
		},
	}); err != nil {
		return err
	}

	existing := loaded.existing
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
