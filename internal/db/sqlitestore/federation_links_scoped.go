package sqlitestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
)

type scopedLinkFoldInput struct {
	groupProjectIDs   []int64
	plan              *feddb.ScopedLinkPlan
	fresh             []db.FoldEvent
	alreadyStored     bool
	overlayProjectUID string
	overlayIssues     map[string]db.FoldIssue
	overlayScope      []string
}

// foldScopedFederatedLinks computes FoldProjection.Links restricted to plan's
// reconciled edges without scanning unrelated group event history.
func foldScopedFederatedLinks(
	ctx context.Context,
	tx *sql.Tx,
	in scopedLinkFoldInput,
) (db.FoldProjection, error) {
	empty := db.FoldProjection{Links: map[db.FoldLinkKey]db.FoldElementState{}}
	if len(in.groupProjectIDs) == 0 || in.plan == nil || in.plan.Empty() {
		return empty, nil
	}
	round1UIDs := in.plan.Round1QueryUIDs()
	var raw []db.FoldEvent
	if len(round1UIDs) > 0 {
		fetched, err := federationScopedLinkEventsByUIDs(ctx, tx, in.groupProjectIDs, round1UIDs)
		if err != nil {
			return db.FoldProjection{}, err
		}
		raw = append(raw, fetched...)
	}
	if !in.alreadyStored {
		for _, ev := range in.fresh {
			if feddb.FederationEventAffectsLinks(ev.Type) {
				raw = append(raw, ev)
			}
		}
	}
	extraChildren := in.plan.ExpandParentChildren(raw)
	if len(extraChildren) > 0 {
		fetched, err := federationScopedLinkEventsByUIDs(ctx, tx, in.groupProjectIDs, extraChildren)
		if err != nil {
			return db.FoldProjection{}, err
		}
		raw = append(raw, fetched...)
	}
	if len(raw) == 0 {
		return empty, nil
	}

	authorRewrites, err := federationGroupAuthorRewriteEvents(ctx, tx, in.groupProjectIDs)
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
				if in.plan.CoversEdge(edge) && edge.FromUID != "" {
					baselineSet[edge.FromUID] = struct{}{}
				}
			}
		}
	}
	if len(baselineSet) > 0 {
		baselineUIDs := slices.Sorted(maps.Keys(baselineSet))
		baselines, err := federationScopedLinkBaselineEvents(ctx, tx, in.groupProjectIDs, baselineUIDs)
		if err != nil {
			return db.FoldProjection{}, err
		}
		raw = append(raw, baselines...)
	}
	raw = append(raw, authorRewrites...)

	// Deduplicate raw events before running FederationMoveBaselineEvents once so
	// move baselines and linkless moves match full group replay identically.
	events := deduplicateFoldEvents(raw)
	events = feddb.FederationMoveBaselineEvents(events)

	var overlay *relayOwnershipOverlay
	if in.overlayProjectUID != "" {
		overlay = &relayOwnershipOverlay{
			projectUID: in.overlayProjectUID,
			issues:     in.overlayIssues,
			scope:      in.overlayScope,
		}
	}
	events, err = filterRelayCrossProjectLinkEventsScoped(ctx, tx, in.groupProjectIDs, events, overlay)
	if err != nil {
		return db.FoldProjection{}, err
	}

	projection := db.FoldEvents(events)
	for key := range projection.Links {
		if !in.plan.CoversEdge(key) {
			delete(projection.Links, key)
		}
	}
	return projection, nil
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

func federationScopedLinkEventsByUIDsQuery(projectIDs []int64, uids []string) (string, []any) {
	query := `
WITH target_projects(id) AS MATERIALIZED (
       SELECT DISTINCT CAST(value AS INTEGER) FROM json_each(?1)
     ),
     query_uids(uid) AS MATERIALIZED (
       SELECT DISTINCT value FROM json_each(?2)
     ),
     cand_ids(id) AS MATERIALIZED (
       SELECT DISTINCT r.event_id
         FROM query_uids q
         CROSS JOIN event_link_refs r ON r.issue_uid = q.uid
     ),
     ext_candidates(uid) AS MATERIALIZED (
       SELECT DISTINCT e.issue_uid
         FROM cand_ids c
         CROSS JOIN events e ON e.id = c.id
        WHERE e.project_id NOT IN (SELECT id FROM target_projects)
          AND e.issue_uid IS NOT NULL
     ),
     ext_in_history(uid) AS MATERIALIZED (
       SELECT ec.uid
         FROM ext_candidates ec
        WHERE EXISTS(SELECT 1 FROM issues i WHERE i.uid = ec.uid AND i.project_id IN (SELECT id FROM target_projects))
           OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid = ec.uid AND h.project_id IN (SELECT id FROM target_projects))
     ),
     moved_uids(uid) AS MATERIALIZED (
       SELECT h.uid
         FROM ext_in_history h
        WHERE EXISTS(SELECT 1 FROM events m WHERE m.issue_uid = h.uid AND m.type = 'issue.moved')
     ),
     reloc_resets(issue_uid, reset_project_id, move_project_id, m_ms, m_cnt, m_orig, m_uid) AS MATERIALIZED (
       SELECT reset.issue_uid, reset.project_id, m.project_id,
              m.hlc_physical_ms, m.hlc_counter, m.origin_instance_uid, m.uid
         FROM ext_in_history h
         CROSS JOIN events reset ON reset.issue_uid = h.uid AND reset.type = 'sync.reset_required'
         JOIN events m ON m.uid = json_extract(reset.payload, '$.move_event_uid') AND m.type = 'issue.snapshot'
        WHERE h.uid NOT IN (SELECT uid FROM moved_uids)
     )
SELECT e.uid, e.origin_instance_uid, p.uid, e.issue_uid, e.related_issue_uid,
       e.type, e.actor,
       CASE
         WHEN e.type NOT IN ('issue.created','issue.snapshot') THEN e.payload
         WHEN COALESCE(e.payload -> 'links', 'null') IN ('null','[]') THEN '{}'
         ELSE json_object('links', e.payload -> 'links')
       END,
       e.hlc_physical_ms, e.hlc_counter, e.created_at
  FROM cand_ids c
  CROSS JOIN events e ON e.id = c.id
  JOIN projects p ON p.id = e.project_id
 WHERE e.project_id IN (SELECT id FROM target_projects)
    OR (e.issue_uid IN (SELECT uid FROM moved_uids)
     OR (EXISTS(SELECT 1 FROM reloc_resets rr WHERE rr.issue_uid = e.issue_uid AND (rr.move_project_id = e.project_id OR rr.reset_project_id = e.project_id))
         AND NOT (e.type = 'issue.snapshot' AND EXISTS(SELECT 1 FROM reloc_resets rr
           WHERE rr.issue_uid = e.issue_uid AND rr.reset_project_id = e.project_id
             AND (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid, e.uid) > (rr.m_ms, rr.m_cnt, rr.m_orig, rr.m_uid)
             AND NOT EXISTS(SELECT 1 FROM reloc_resets back
               WHERE back.issue_uid = e.issue_uid AND back.move_project_id = e.project_id
                 AND (back.m_ms, back.m_cnt, back.m_orig, back.m_uid) > (rr.m_ms, rr.m_cnt, rr.m_orig, rr.m_uid)
                 AND (back.m_ms, back.m_cnt, back.m_orig, back.m_uid) <= (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid, e.uid))))))`
	return query, []any{encodeFederationProjectIDArray(projectIDs), encodeFederationUIDArray(uids)}
}

type scopedLinkEventFetchObserverKey struct{}

func federationScopedLinkEventsByUIDs(ctx context.Context, tx *sql.Tx, projectIDs []int64, uids []string) ([]db.FoldEvent, error) {
	if len(projectIDs) == 0 || len(uids) == 0 {
		return nil, nil
	}
	query, args := federationScopedLinkEventsByUIDsQuery(projectIDs, uids)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped federated link events: %w", err)
	}
	events, err := scanFederationFoldEventsWithBaseline(rows, false)
	if err != nil {
		return nil, err
	}
	if observe, _ := ctx.Value(scopedLinkEventFetchObserverKey{}).(func([]string, int)); observe != nil {
		observe(uids, len(events))
	}
	return events, nil
}

func federationScopedLinkBaselineEventsQuery(projectIDs []int64, uids []string) (string, []any) {
	query := `
WITH target_projects(id) AS MATERIALIZED (
       SELECT DISTINCT CAST(value AS INTEGER) FROM json_each(?1)
     ),
     scope(uid) AS MATERIALIZED (
       SELECT DISTINCT value FROM json_each(?2)
     ),
     in_history(uid) AS MATERIALIZED (
       SELECT s.uid
         FROM scope s
        WHERE EXISTS(SELECT 1 FROM issues i WHERE i.uid = s.uid AND i.project_id IN (SELECT id FROM target_projects))
           OR EXISTS(SELECT 1 FROM events h WHERE h.issue_uid = s.uid AND h.project_id IN (SELECT id FROM target_projects))
     ),
     moved_uids(uid) AS MATERIALIZED (
       SELECT h.uid
         FROM in_history h
        WHERE EXISTS(SELECT 1 FROM events m WHERE m.issue_uid = h.uid AND m.type = 'issue.moved')
     ),
     reloc_resets(issue_uid, reset_project_id, move_project_id, m_ms, m_cnt, m_orig, m_uid) AS MATERIALIZED (
       SELECT reset.issue_uid, reset.project_id, m.project_id,
              m.hlc_physical_ms, m.hlc_counter, m.origin_instance_uid, m.uid
         FROM in_history h
         CROSS JOIN events reset ON reset.issue_uid = h.uid AND reset.type = 'sync.reset_required'
         JOIN events m ON m.uid = json_extract(reset.payload, '$.move_event_uid') AND m.type = 'issue.snapshot'
        WHERE h.uid NOT IN (SELECT uid FROM moved_uids)
     )
SELECT e.uid, e.origin_instance_uid, p.uid, e.issue_uid, e.related_issue_uid,
       e.type, e.actor,
       CASE
         WHEN e.type NOT IN ('issue.created','issue.snapshot') THEN e.payload
         WHEN COALESCE(e.payload -> 'links', 'null') IN ('null','[]') THEN '{}'
         ELSE json_object('links', e.payload -> 'links')
       END,
       e.hlc_physical_ms, e.hlc_counter, e.created_at
  FROM scope s
  CROSS JOIN events e ON e.issue_uid = s.uid
  JOIN projects p ON p.id = e.project_id
 WHERE e.type IN ('issue.created', 'issue.snapshot', 'issue.moved')
   AND (e.project_id IN (SELECT id FROM target_projects)
     OR e.issue_uid IN (SELECT uid FROM moved_uids)
     OR (EXISTS(SELECT 1 FROM reloc_resets r WHERE r.issue_uid = e.issue_uid AND (r.move_project_id = e.project_id OR r.reset_project_id = e.project_id))
         AND NOT (e.type = 'issue.snapshot' AND EXISTS(SELECT 1 FROM reloc_resets r
           WHERE r.issue_uid = e.issue_uid AND r.reset_project_id = e.project_id
             AND (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid, e.uid) > (r.m_ms, r.m_cnt, r.m_orig, r.m_uid)
             AND NOT EXISTS(SELECT 1 FROM reloc_resets back
               WHERE back.issue_uid = e.issue_uid AND back.move_project_id = e.project_id
                 AND (back.m_ms, back.m_cnt, back.m_orig, back.m_uid) > (r.m_ms, r.m_cnt, r.m_orig, r.m_uid)
                 AND (back.m_ms, back.m_cnt, back.m_orig, back.m_uid) <= (e.hlc_physical_ms, e.hlc_counter, e.origin_instance_uid, e.uid))))))`
	return query, []any{encodeFederationProjectIDArray(projectIDs), encodeFederationUIDArray(uids)}
}

func federationScopedLinkBaselineEvents(ctx context.Context, tx *sql.Tx, projectIDs []int64, uids []string) ([]db.FoldEvent, error) {
	if len(projectIDs) == 0 || len(uids) == 0 {
		return nil, nil
	}
	query, args := federationScopedLinkBaselineEventsQuery(projectIDs, uids)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped federated link baselines: %w", err)
	}
	return scanFederationFoldEventsWithBaseline(rows, false)
}

func federationGroupAuthorRewriteEventsQuery(projectIDs []int64) (string, []any) {
	query := `
WITH target_projects(id) AS MATERIALIZED (
       SELECT DISTINCT CAST(value AS INTEGER) FROM json_each(?1)
     )
SELECT e.uid, e.origin_instance_uid, p.uid, e.issue_uid, e.related_issue_uid,
       e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.created_at
  FROM target_projects tp
  CROSS JOIN events e INDEXED BY idx_events_project_events ON e.project_id = tp.id
  JOIN projects p ON p.id = e.project_id
 WHERE e.type LIKE 'project.%' AND e.type = 'project.author_rewritten'`
	return query, []any{encodeFederationProjectIDArray(projectIDs)}
}

func federationGroupAuthorRewriteEvents(ctx context.Context, tx *sql.Tx, projectIDs []int64) ([]db.FoldEvent, error) {
	if len(projectIDs) == 0 {
		return nil, nil
	}
	query, args := federationGroupAuthorRewriteEventsQuery(projectIDs)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list group author rewrite events: %w", err)
	}
	return scanFederationFoldEventsWithBaseline(rows, false)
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
WITH scope(uid) AS MATERIALIZED (SELECT DISTINCT value FROM json_each(?1)),
     target_projects(id) AS MATERIALIZED (SELECT DISTINCT CAST(value AS INTEGER) FROM json_each(?2))
SELECT i.uid, i.id, i.project_id
  FROM scope s
  CROSS JOIN issues i ON i.uid = s.uid
 WHERE i.project_id IN (SELECT id FROM target_projects)`,
		encodeFederationUIDArray(uids), encodeFederationProjectIDArray(projectIDs))
	if err != nil {
		return nil, fmt.Errorf("list scoped federation group issues: %w", err)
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
			return nil, fmt.Errorf("scan scoped federation group issue: %w", err)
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
		return nil, fmt.Errorf("iterate scoped federation group issues: %w", err)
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

	// Pre-populate known adjacency sets so absence of rows proves no persisted edge.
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

	args := []any{encodeFederationProjectIDArray(projectIDs)}
	var branches []string
	addArg := func(uids []string) int {
		args = append(args, encodeFederationUIDArray(uids))
		return len(args)
	}
	if len(fullUIDs) > 0 {
		idx := addArg(fullUIDs)
		branches = append(branches,
			fmt.Sprintf(`SELECT l.id FROM json_each(?%d) u CROSS JOIN links l ON l.from_issue_uid = u.value`, idx),
			fmt.Sprintf(`SELECT l.id FROM json_each(?%d) u CROSS JOIN links l ON l.to_issue_uid = u.value`, idx),
		)
	}
	if len(parentFromUIDs) > 0 {
		idx := addArg(parentFromUIDs)
		branches = append(branches,
			fmt.Sprintf(`SELECT l.id FROM json_each(?%d) u CROSS JOIN links l ON l.from_issue_uid = u.value WHERE l.type = 'parent'`, idx),
		)
	}
	if len(parentToUIDs) > 0 {
		idx := addArg(parentToUIDs)
		branches = append(branches,
			fmt.Sprintf(`SELECT l.id FROM json_each(?%d) u CROSS JOIN links l ON l.to_issue_uid = u.value WHERE l.type = 'parent'`, idx),
		)
	}
	if len(edgeQueryUIDs) > 0 {
		idx := addArg(edgeQueryUIDs)
		branches = append(branches,
			fmt.Sprintf(`SELECT l.id FROM json_each(?%d) u CROSS JOIN links l ON l.from_issue_uid = u.value`, idx),
			fmt.Sprintf(`SELECT l.id FROM json_each(?%d) u CROSS JOIN links l ON l.to_issue_uid = u.value`, idx),
		)
	}
	if len(branches) == 0 {
		return res, nil
	}

	//nolint:gosec // G202: only fixed SQL clauses and bound placeholder indices enter the query.
	query := `
WITH target_projects(id) AS MATERIALIZED (
       SELECT DISTINCT CAST(value AS INTEGER) FROM json_each(?1)
     ),
     link_ids(id) AS (
       ` + strings.Join(branches, "\n       UNION\n       ") + `
     )
SELECT l.id, l.from_issue_id, l.to_issue_id, l.from_issue_uid, l.to_issue_uid, l.type, l.author, CAST(l.created_at AS TEXT)
  FROM link_ids lid
  CROSS JOIN links l ON l.id = lid.id
  JOIN issues f ON f.id = l.from_issue_id
  JOIN issues t ON t.id = l.to_issue_id
 WHERE f.project_id IN (SELECT id FROM target_projects)
   AND t.project_id IN (SELECT id FROM target_projects)`

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return scopedExistingLinksResult{}, fmt.Errorf("list scoped federated links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row federatedLinkRow
		if err := rows.Scan(&row.id, &row.fromID, &row.toID, &row.fromUID, &row.toUID, &row.typ, &row.author, &row.createdAt); err != nil {
			return scopedExistingLinksResult{}, fmt.Errorf("scan scoped federated link: %w", err)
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
	if err := rows.Err(); err != nil {
		return scopedExistingLinksResult{}, fmt.Errorf("iterate scoped federated links: %w", err)
	}
	return res, nil
}

func fetchFederatedGroupParents(ctx context.Context, tx *sql.Tx, projectIDs []int64, childUIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(projectIDs) == 0 || len(childUIDs) == 0 {
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, `
WITH target_projects(id) AS MATERIALIZED (
       SELECT DISTINCT CAST(value AS INTEGER) FROM json_each(?1)
     )
SELECT l.from_issue_uid, l.to_issue_uid
  FROM json_each(?2) u
  CROSS JOIN links l ON l.from_issue_uid = u.value
  JOIN issues f ON f.id = l.from_issue_id
  JOIN issues t ON t.id = l.to_issue_id
 WHERE l.type = 'parent'
   AND f.project_id IN (SELECT id FROM target_projects)
   AND t.project_id IN (SELECT id FROM target_projects)`,
		encodeFederationProjectIDArray(projectIDs), encodeFederationUIDArray(childUIDs))
	if err != nil {
		return nil, fmt.Errorf("fetch federated parent links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, fmt.Errorf("scan federated parent link: %w", err)
		}
		out[child] = parent
	}
	return out, rows.Err()
}

func fetchFederatedGroupChildren(ctx context.Context, tx *sql.Tx, projectIDs []int64, parentUIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(projectIDs) == 0 || len(parentUIDs) == 0 {
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, `
WITH target_projects(id) AS MATERIALIZED (
       SELECT DISTINCT CAST(value AS INTEGER) FROM json_each(?1)
     )
SELECT l.to_issue_uid, l.from_issue_uid
  FROM json_each(?2) u
  CROSS JOIN links l ON l.to_issue_uid = u.value
  JOIN issues f ON f.id = l.from_issue_id
  JOIN issues t ON t.id = l.to_issue_id
 WHERE l.type = 'parent'
   AND f.project_id IN (SELECT id FROM target_projects)
   AND t.project_id IN (SELECT id FROM target_projects)`,
		encodeFederationProjectIDArray(projectIDs), encodeFederationUIDArray(parentUIDs))
	if err != nil {
		return nil, fmt.Errorf("fetch federated child links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var parent, child string
		if err := rows.Scan(&parent, &child); err != nil {
			return nil, fmt.Errorf("scan federated child link: %w", err)
		}
		out[parent] = append(out[parent], child)
	}
	return out, rows.Err()
}

func validateScopedFederatedParentGraphTx(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	plan *feddb.ScopedLinkPlan,
	desired []db.FoldLinkKey,
	existing map[db.FoldLinkKey]federatedLinkRow,
	knownParents map[string]string,
	knownChildren map[string][]string,
) error {
	existingKeys := make([]db.FoldLinkKey, 0, len(existing))
	for key := range existing {
		existingKeys = append(existingKeys, key)
	}
	return feddb.ValidateScopedFederatedParentGraph(feddb.ScopedParentGraphInput{
		Plan:          plan,
		Desired:       desired,
		Existing:      existingKeys,
		KnownParents:  knownParents,
		KnownChildren: knownChildren,
		FetchParents: func(uids []string) (map[string]string, error) {
			return fetchFederatedGroupParents(ctx, tx, projectIDs, uids)
		},
		FetchChildren: func(uids []string) (map[string][]string, error) {
			return fetchFederatedGroupChildren(ctx, tx, projectIDs, uids)
		},
	})
}

func reconcileFederatedLinksScopedPlan(
	ctx context.Context,
	tx *sql.Tx,
	binding db.FederationBinding,
	currentProjectID int64,
	currentIssueIDs map[string]int64,
	currentIssueScope []string,
	plan *feddb.ScopedLinkPlan,
	bumped map[int64]struct{},
) error {
	if plan == nil || plan.Empty() {
		return nil
	}
	projectIDs, err := federationBindingGroupProjectIDs(ctx, tx, binding)
	if err != nil {
		return err
	}
	projection, err := foldScopedFederatedLinks(ctx, tx, scopedLinkFoldInput{
		groupProjectIDs: projectIDs,
		plan:            plan,
		alreadyStored:   true,
	})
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
	issueIDs, err := federationGroupIssueIDsScoped(ctx, tx, projectIDs, currentProjectID, currentIssueIDs, currentIssueScope, slices.Sorted(maps.Keys(endpointSet)))
	if err != nil {
		return err
	}

	var desiredKeys []db.FoldLinkKey
	var newParentTargets, newParentChildren []string
	for key, state := range projection.Links {
		if !state.Present {
			continue
		}
		if _, fromOK := issueIDs[key.FromUID]; !fromOK {
			continue
		}
		if _, toOK := issueIDs[key.ToUID]; !toOK {
			continue
		}
		desiredKeys = append(desiredKeys, key)
		if key.Type == "parent" {
			newParentChildren = append(newParentChildren, key.FromUID)
			newParentTargets = append(newParentTargets, key.ToUID)
		}
	}

	loaded, err := federatedScopedLinksAndNeighbors(ctx, tx, projectIDs, plan, newParentTargets, newParentChildren)
	if err != nil {
		return err
	}
	if err := validateScopedFederatedParentGraphTx(ctx, tx, projectIDs, plan, desiredKeys, loaded.existing, loaded.knownParents, loaded.knownChildren); err != nil {
		return err
	}
	return reconcileFederatedLinkRows(ctx, tx, projection, issueIDs, loaded.existing, bumped)
}

type relayOwnershipOverlay struct {
	projectUID string
	issues     map[string]db.FoldIssue
	scope      []string
}

func loadRelayOriginClassifierForEvents(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	events []db.FoldEvent,
) (relayOriginClassifier, error) {
	c := relayOriginClassifier{relaySpokes: map[string]struct{}{}, receipts: map[string]struct{}{}}
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='instance_uid'`).Scan(&c.instanceUID); err != nil {
		return c, fmt.Errorf("read instance uid: %w", err)
	}
	placeholders, args := projectIDPlaceholders(projectIDs)
	//nolint:gosec // The IN clause contains only count-derived placeholders; project IDs stay bound.
	spokeRows, err := tx.QueryContext(ctx, `
		SELECT p.uid
		  FROM projects p JOIN federation_bindings b ON b.project_id=p.id
		 WHERE p.id IN (`+placeholders+`) AND b.role=? AND b.relay_config IS NOT NULL`,
		append(append([]any(nil), args...), string(db.FederationRoleSpoke))...)
	if err != nil {
		return c, fmt.Errorf("list relay spoke projects: %w", err)
	}
	if err := scanRelayClassifierKeys(spokeRows, c.relaySpokes, 1); err != nil {
		return c, fmt.Errorf("scan relay spoke projects: %w", err)
	}

	type receiptKey struct {
		ProjectUID string `json:"p"`
		EventUID   string `json:"e"`
	}
	seen := map[receiptKey]struct{}{}
	var candidates []receiptKey
	for _, ev := range events {
		if ev.OriginInstanceUID == c.instanceUID || ev.ProjectUID == "" || ev.UID == "" {
			continue
		}
		if _, isSpoke := c.relaySpokes[ev.ProjectUID]; isSpoke {
			continue
		}
		k := receiptKey{ProjectUID: ev.ProjectUID, EventUID: ev.UID}
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			candidates = append(candidates, k)
		}
	}
	if len(candidates) == 0 {
		return c, nil
	}
	encoded, err := json.Marshal(candidates)
	if err != nil {
		return c, err
	}
	receiptRows, err := tx.QueryContext(ctx, `
		SELECT r.project_uid, r.event_uid
		  FROM json_each(?) AS j
		  CROSS JOIN federation_event_provenance r
		    ON r.project_uid = json_extract(j.value, '$.p')
		   AND r.event_uid = json_extract(j.value, '$.e')
		 WHERE json_extract(r.receipt,'$.ingress_instance_uid') <> ?`,
		string(encoded), c.instanceUID)
	if err != nil {
		return c, fmt.Errorf("list scoped relay receipts: %w", err)
	}
	if err := scanRelayClassifierKeys(receiptRows, c.receipts, 2); err != nil {
		return c, fmt.Errorf("scan scoped relay receipts: %w", err)
	}
	return c, nil
}

func filterRelayCrossProjectLinkEventsScoped(
	ctx context.Context,
	tx *sql.Tx,
	projectIDs []int64,
	events []db.FoldEvent,
	overlay *relayOwnershipOverlay,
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
	owners, err := relayLinkEndpointProjects(ctx, tx, events)
	if err != nil {
		return nil, err
	}
	if overlay != nil {
		for _, uid := range overlay.scope {
			if owners[uid] == overlay.projectUID {
				if _, ok := overlay.issues[uid]; !ok {
					delete(owners, uid)
				}
			}
		}
		for uid, issue := range overlay.issues {
			if issue.ProjectUID == overlay.projectUID {
				owners[uid] = overlay.projectUID
			}
		}
	}
	return filterRelayLinkEvents(ctx, tx, events, classifier, owners)
}
