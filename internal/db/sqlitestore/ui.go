package sqlitestore

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kit/search/textmatch"
	"modernc.org/sqlite"
)

var _ db.UIStore = (*Store)(nil)

func init() {
	// The full-text triggers in schema.sql call kata_fold, so every connection
	// that writes issues, comments, or events needs it.
	sqlite.MustRegisterDeterministicScalarFunction("kata_fold", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		text, ok := args[0].(string)
		if !ok {
			return nil, nil
		}
		return textmatch.Fold(text), nil
	})
	// kata_contains folds the stored text. The caller passes a folded word.
	sqlite.MustRegisterDeterministicScalarFunction("kata_contains", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		text, textOK := args[0].(string)
		word, wordOK := args[1].(string)
		return textOK && wordOK && strings.Contains(textmatch.Fold(text), word), nil
	})
}

// UIEventCursor returns the cheap durable high-water mark used for validators.
func (d *Store) UIEventCursor(ctx context.Context) (int64, error) {
	return maxUIEventID(ctx, d)
}

// ReadUISnapshot captures browser projection rows and their cursor in one
// read-only transaction. Projection shaping starts only after every row has
// been collected from that transaction.
func (d *Store) ReadUISnapshot(ctx context.Context, query db.UISnapshotQuery) (db.UISnapshotData, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.UISnapshotData{}, fmt.Errorf("begin UI snapshot read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	query.AllowedIssueIDs, err = readIssueScopeIDs(ctx, tx, query.IssueScope, query.AllowedIssueIDs)
	if err != nil {
		return db.UISnapshotData{}, err
	}

	cursor, err := maxUIEventID(ctx, tx)
	if err != nil {
		return db.UISnapshotData{}, err
	}

	reuseAuthority := query.ReuseAuthorityCursor != nil && *query.ReuseAuthorityCursor == cursor
	inboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, false)
	if err != nil {
		return db.UISnapshotData{}, err
	}
	projects := []db.UIProject{}
	var projectNames map[int64]string
	if reuseAuthority {
		projectNames, err = readUIProjectNames(ctx, tx)
	} else {
		projects, projectNames, err = readUIProjects(ctx, tx, inboxUID, d.uiProjectStatsRead)
	}
	if err != nil {
		return db.UISnapshotData{}, err
	}
	if d.uiReadStage != nil {
		if err := d.uiReadStage(ctx); err != nil {
			return db.UISnapshotData{}, fmt.Errorf("UI read stage: %w", err)
		}
	}
	data := db.UISnapshotData{
		Cursor:          cursor,
		Projects:        []db.UIProject{},
		Issues:          []db.UIIssue{},
		CollectionLinks: []db.UILink{},
		Comments:        []db.Comment{}, SelectedLabels: []db.IssueLabel{},
		SelectedLinks: []db.UILink{}, Recurrences: []db.Recurrence{},
		History: []db.Event{}, GraphIssues: []db.UIIssue{}, GraphLinks: []db.UILink{},
		GraphEdges: []db.UIGraphEdge{}, GraphUnresolvedRefs: []db.UIGraphUnresolvedRef{},
	}
	if reuseAuthority {
		data.AuthorityReused = true
	} else {
		data.Projects = projects
		data.Issues, data.ClosedTotal, err = readUIIssues(ctx, tx, query, projectNames, inboxUID)
		if err != nil {
			return db.UISnapshotData{}, err
		}
		data.CollectionLinks, err = readUICollectionLinks(ctx, tx, data.Issues, query.AllowedIssueIDs, d.uiLinkDetailRead)
		if err != nil {
			return db.UISnapshotData{}, err
		}
		if query.IncludeDescendants {
			data.DescendantIssues, data.DescendantLinks, err = readUIDescendants(ctx, tx, query, projectNames, data.Issues)
			if err != nil {
				return db.UISnapshotData{}, err
			}
		}
	}
	if query.SelectedIssueUID != "" {
		selected, recurrenceTimezone, err := readUIIssueByUID(ctx, tx, query.SelectedIssueUID, projectNames, query.AllowedIssueIDs)
		if err != nil {
			if !errors.Is(err, db.ErrNotFound) {
				return db.UISnapshotData{}, err
			}
			if query.AllowedIssueIDs != nil {
				data.SelectedState = "missing"
			} else {
				data.SelectedState, err = readUISelectedState(ctx, tx, query.SelectedIssueUID)
				if err != nil {
					return db.UISnapshotData{}, err
				}
			}
		} else {
			if err := db.ProjectUIPlanningDates(&selected, query, scheduleDefaultTimezone(recurrenceTimezone, query.DefaultTimezone)); err != nil {
				return db.UISnapshotData{}, fmt.Errorf(
					"read UI selected issue %s dates: %w", selected.UID, err,
				)
			}
			data.SelectedState = "available"
			data.SelectedIssue = &selected
			data.CommentGraph, err = db.ReadCommentGraphTx(ctx, tx,
				db.CommentGraphQuery{ProjectID: selected.ProjectID, AllowedIssueIDs: query.AllowedIssueIDs, SelectedIssueID: selected.ID},
				func(int) string { return "?" },
				func(value string) (time.Time, error) { return time.Parse(time.RFC3339Nano, value) },
				db.SQLiteCommentReplyTargetUIDExpr, db.SQLiteCommentUIDExpr,
				strings.ReplaceAll(commentAttributionColumn, "comments.", "c."),
				commentGraphAllowedIssueIDs,
			)
			if err != nil {
				return db.UISnapshotData{}, err
			}
			for _, record := range data.CommentGraph.Comments {
				if record.Comment.IssueID == selected.ID {
					data.Comments = append(data.Comments, record.Comment)
				}
			}
			slices.SortFunc(data.Comments, func(a, b db.Comment) int {
				return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
			})
			data.SelectedLabels, err = readUIIssueLabels(ctx, tx, selected.ID)
			if err != nil {
				return db.UISnapshotData{}, err
			}
			data.SelectedLinks, err = readUILinksForIssue(ctx, tx, selected.ID, query.AllowedIssueIDs)
			if err != nil {
				return db.UISnapshotData{}, err
			}
			if query.IncludeHistory {
				data.History, err = readUIHistory(ctx, tx, selected.UID)
				if err != nil {
					return db.UISnapshotData{}, err
				}
			}
		}
	}
	// Scoped requests never display recurrences (the handler clears them),
	// so hydration is skipped entirely instead of reading rows outside the
	// authorization candidate set.
	recurrenceProjectUID := query.ProjectUID
	if data.SelectedIssue != nil {
		recurrenceProjectUID = data.SelectedIssue.ProjectUID
	}
	if recurrenceProjectUID != "" && query.AllowedIssueIDs == nil {
		data.Recurrences, err = readUIRecurrences(ctx, tx, recurrenceProjectUID)
		if err != nil {
			return db.UISnapshotData{}, err
		}
	}
	if query.IncludeGraph && data.SelectedIssue != nil {
		data.GraphIssues, err = readUIGraphIssues(ctx, tx, query, projectNames, data.SelectedIssue.ID)
		if err != nil {
			return db.UISnapshotData{}, err
		}
		data.GraphLinks, err = readUIGraphLinks(ctx, tx, data.GraphIssues)
		if err != nil {
			return db.UISnapshotData{}, err
		}
		// Graph edges exist only when one endpoint is outside the visible
		// set. For scoped requests that endpoint is always outside the
		// authorization candidate set and the handler drops the edge, so the
		// per-endpoint existence probes are skipped entirely.
		if query.AllowedIssueIDs == nil {
			data.GraphEdges, data.GraphUnresolvedRefs, err = readUIGraphUnresolved(ctx, tx, data.GraphIssues)
			if err != nil {
				return db.UISnapshotData{}, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return db.UISnapshotData{}, fmt.Errorf("commit UI snapshot read: %w", err)
	}
	return data, nil
}

func readUIGraphIssues(
	ctx context.Context, tx *sql.Tx, query db.UISnapshotQuery,
	projectNames map[int64]string, sourceID int64,
) ([]db.UIIssue, error) {
	args := []any{sourceID}
	eligible := func() string {
		args = append(args, db.SystemProjectName)
		predicate := `i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?`
		predicate += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
		allowPredicate, allowArgs := uiSQLiteIssueAllowlist(`i.id`, query.AllowedIssueIDs)
		if allowPredicate != "" {
			predicate += " AND " + allowPredicate
			args = append(args, allowArgs...)
		}
		return predicate
	}
	// #nosec G202 -- eligible builds fixed predicates and placeholders; all values stay bound.
	statement := `WITH RECURSIVE graph_reach(id) AS (
		SELECT ?
		UNION
		SELECT i.id FROM graph_reach r
		JOIN links l ON l.from_issue_id = r.id
		JOIN issues i ON i.id = l.to_issue_id
		JOIN projects p ON p.id = i.project_id
		WHERE ` + eligible() + `
		UNION
		SELECT i.id FROM graph_reach r
		JOIN links l ON l.to_issue_id = r.id
		JOIN issues i ON i.id = l.from_issue_id
		JOIN projects p ON p.id = i.project_id
		WHERE ` + eligible() + `
	) ` + issueSelect + ` WHERE i.id IN (SELECT id FROM graph_reach) ORDER BY i.uid`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI graph issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	issues := []db.UIIssue{}
	for rows.Next() {
		issue, err := scanIssue(ctx, rows)
		if err != nil {
			return nil, err
		}
		issues = append(issues, makeUIIssue(issue, projectNames[issue.ProjectID], nil))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate UI graph issues: %w", err)
	}
	if err := readUILabelsForIssues(ctx, tx, issues); err != nil {
		return nil, err
	}
	return issues, nil
}

// readUIDescendants walks parent links down from the collection issues through
// readable issues only, so an unreadable issue also hides its subtree.
func readUIDescendants(
	ctx context.Context, tx *sql.Tx, query db.UISnapshotQuery,
	projectNames map[int64]string, collection []db.UIIssue,
) ([]db.UIIssue, []db.UILink, error) {
	if len(collection) == 0 {
		return []db.UIIssue{}, []db.UILink{}, nil
	}
	seedIDs := make([]int64, 0, len(collection))
	for _, issue := range collection {
		seedIDs = append(seedIDs, issue.ID)
	}
	seed, _ := json.Marshal(seedIDs)
	args := []any{string(seed), db.SystemProjectName}
	predicate := `i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?`
	predicate += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	allowPredicate, allowArgs := uiSQLiteIssueAllowlist(`i.id`, query.AllowedIssueIDs)
	if allowPredicate != "" {
		predicate += " AND " + allowPredicate
		args = append(args, allowArgs...)
	}
	args = append(args, string(seed))
	// #nosec G202 -- predicate holds fixed SQL fragments and placeholders; all values stay bound.
	statement := `WITH RECURSIVE descendants(id) AS (
		SELECT value FROM json_each(?)
		UNION
		SELECT i.id FROM descendants d
		JOIN links l ON l.to_issue_id = d.id AND l.type = 'parent'
		JOIN issues i ON i.id = l.from_issue_id
		JOIN projects p ON p.id = i.project_id
		WHERE ` + predicate + `
	) ` + scheduledIssueSelect + ` WHERE i.id IN (SELECT id FROM descendants)
		AND i.id NOT IN (SELECT value FROM json_each(?)) ORDER BY i.uid`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("read UI descendant issues: %w", err)
	}
	defer func() { _ = rows.Close() }()
	issues := []db.UIIssue{}
	for rows.Next() {
		issue, recurrenceTimezone, err := scanScheduledIssue(ctx, rows)
		if err != nil {
			return nil, nil, err
		}
		uiIssue := makeUIIssue(issue, projectNames[issue.ProjectID], nil)
		// The view's dates without its match: descendants ignore the filters.
		uiIssue.ScheduledOnDate, uiIssue.DeadlineOnDate, _, err = db.MatchUICalendarView(
			string(issue.Metadata), query,
			scheduleDefaultTimezone(recurrenceTimezone, query.DefaultTimezone),
		)
		if err != nil {
			return nil, nil, fmt.Errorf("read UI descendant %s calendar schedule: %w", issue.UID, err)
		}
		issues = append(issues, uiIssue)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate UI descendant issues: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("close UI descendant issues: %w", err)
	}
	if len(issues) == 0 {
		return issues, []db.UILink{}, nil
	}
	if err := readUILabelsForIssues(ctx, tx, issues); err != nil {
		return nil, nil, err
	}
	if err := readUICommentCounts(ctx, tx, issues); err != nil {
		return nil, nil, err
	}
	childIDs := make([]int64, 0, len(issues))
	for _, issue := range issues {
		childIDs = append(childIDs, issue.ID)
	}
	childSet, childArgs := uiSQLiteIssueAllowlist("l.from_issue_id", childIDs)
	parentSet, parentArgs := uiSQLiteIssueAllowlist("l.to_issue_id", slices.Concat(childIDs, seedIDs))
	linkRows, err := tx.QueryContext(ctx,
		uiLinkSelect+` WHERE l.type = 'parent' AND `+childSet+` AND `+parentSet+` ORDER BY l.id`,
		append(childArgs, parentArgs...)...)
	if err != nil {
		return nil, nil, fmt.Errorf("read UI descendant links: %w", err)
	}
	links, err := collectUIDetailedLinks(linkRows)
	if err != nil {
		return nil, nil, err
	}
	db.RecordExposedUILinks(ctx, links)
	return issues, links, nil
}

// ReadUIReferenceHydration captures bounded issue summaries, their owning
// project IDs, and the event cursor in one read-only transaction.
func (d *Store) ReadUIReferenceHydration(
	ctx context.Context,
	query db.UIReferencesQuery,
) (db.UIReferenceHydration, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.UIReferenceHydration{}, fmt.Errorf("begin UI reference hydration read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	query.AllowedIssueIDs, err = readIssueScopeIDs(ctx, tx, query.IssueScope, query.AllowedIssueIDs)
	if err != nil {
		return db.UIReferenceHydration{}, err
	}

	limit := query.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	capture := db.UIReferenceHydration{References: db.UIReferencesData{
		Projects: []db.Project{}, Issues: []db.UIIssueReference{},
		Owners: []string{}, Labels: []string{},
	}}
	capture.ResolvedUIDs, capture.ProjectIDs, err = readUIReferenceScope(ctx, tx, query.IssueUIDs)
	if err != nil {
		return db.UIReferenceHydration{}, err
	}
	capture.References.Issues, err = readUIReferenceIssues(ctx, tx, query, limit)
	if err != nil {
		return db.UIReferenceHydration{}, err
	}
	capture.References.Cursor, err = maxUIEventID(ctx, tx)
	if err != nil {
		return db.UIReferenceHydration{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.UIReferenceHydration{}, fmt.Errorf("commit UI reference hydration read: %w", err)
	}
	return capture, nil
}

// ReadUIReferences captures bounded typeahead choices and their cursor in one
// read-only transaction.
func (d *Store) ReadUIReferences(ctx context.Context, query db.UIReferencesQuery) (db.UIReferencesData, error) {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return db.UIReferencesData{}, fmt.Errorf("begin UI references read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	query.AllowedIssueIDs, err = readIssueScopeIDs(ctx, tx, query.IssueScope, query.AllowedIssueIDs)
	if err != nil {
		return db.UIReferencesData{}, err
	}

	limit := query.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	data := db.UIReferencesData{
		Projects: []db.Project{}, Issues: []db.UIIssueReference{}, Owners: []string{}, Labels: []string{},
	}
	if query.Query == "" {
		inboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, false)
		if err != nil {
			return db.UIReferencesData{}, err
		}
		projects, _, err := readUIProjectRows(ctx, tx, inboxUID)
		if err != nil {
			return db.UIReferencesData{}, err
		}
		for _, project := range projects {
			if len(data.Projects) == limit {
				break
			}
			data.Projects = append(data.Projects, project.Project)
		}
	}
	if d.uiReadStage != nil {
		if err := d.uiReadStage(ctx); err != nil {
			return db.UIReferencesData{}, fmt.Errorf("UI read stage: %w", err)
		}
	}
	data.Issues, err = readUIReferenceIssues(ctx, tx, query, limit)
	if err != nil {
		return db.UIReferencesData{}, err
	}
	if query.Query == "" {
		_, restricted := db.AuthorizedProjects(ctx)
		unrestricted := !restricted && query.AllowedIssueIDs == nil
		var ownerStatement string
		var ownerArgs []any
		if unrestricted {
			ownerStatement, ownerArgs = uiReferenceOwnersQuery, []any{db.SystemProjectName, limit}
		} else {
			ownerStatement = `
				SELECT i.owner, MIN(i.id)
				FROM issues i JOIN projects p ON p.id = i.project_id
				WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ? AND i.owner IS NOT NULL AND i.owner <> ''
			`
			ownerArgs = []any{db.SystemProjectName}
			ownerStatement, ownerArgs = appendUIReferenceIssueScopeSQLite(ownerStatement, ownerArgs, query.AllowedIssueIDs)
			ownerStatement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &ownerArgs)
			ownerStatement += ` GROUP BY i.owner ORDER BY i.owner LIMIT ?`
			ownerArgs = append(ownerArgs, limit)
		}
		data.Owners, err = readUIReferenceSuggestions(ctx, tx, ownerStatement, ownerArgs...)
		if err != nil {
			return db.UIReferencesData{}, err
		}
		var labelStatement string
		var labelArgs []any
		if unrestricted {
			labelStatement, labelArgs = uiReferenceLabelsQuery, []any{db.SystemProjectName, limit}
		} else {
			labelStatement = `
				SELECT il.label, MIN(i.id)
				FROM issue_labels il
				JOIN issues i ON i.id = il.issue_id
				JOIN projects p ON p.id = i.project_id
				WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?
			`
			labelArgs = []any{db.SystemProjectName}
			labelStatement, labelArgs = appendUIReferenceIssueScopeSQLite(labelStatement, labelArgs, query.AllowedIssueIDs)
			labelStatement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &labelArgs)
			labelStatement += ` GROUP BY il.label ORDER BY il.label LIMIT ?`
			labelArgs = append(labelArgs, limit)
		}
		data.Labels, err = readUIReferenceSuggestions(ctx, tx, labelStatement, labelArgs...)
		if err != nil {
			return db.UIReferencesData{}, err
		}
	}
	data.Cursor, err = maxUIEventID(ctx, tx)
	if err != nil {
		return db.UIReferencesData{}, err
	}
	if err := tx.Commit(); err != nil {
		return db.UIReferencesData{}, fmt.Errorf("commit UI references read: %w", err)
	}
	return data, nil
}

// CROSS JOIN keeps each seek in index order even after ANALYZE.
const uiReferenceOwnersQuery = `WITH RECURSIVE choices(value, issue_id) AS (
	SELECT owner, id FROM (
		SELECT i.owner, i.id FROM issues i CROSS JOIN projects p ON p.id = i.project_id
		WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?1 AND i.owner IS NOT NULL AND i.owner <> ''
		ORDER BY i.owner, i.id LIMIT 1
	)
	UNION ALL
	SELECT i.owner, i.id FROM choices prev JOIN issues i ON i.id = (
		SELECT i.id FROM issues i CROSS JOIN projects p ON p.id = i.project_id
		WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?1 AND i.owner IS NOT NULL AND i.owner > prev.value
		ORDER BY i.owner, i.id LIMIT 1
	)
	LIMIT ?2
) SELECT value, issue_id FROM choices ORDER BY value`

const uiReferenceLabelsQuery = `WITH RECURSIVE choices(value, issue_id) AS (
	SELECT label, issue_id FROM (
		SELECT il.label, il.issue_id FROM issue_labels il JOIN issues i ON i.id = il.issue_id JOIN projects p ON p.id = i.project_id
		WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?1
		ORDER BY il.label LIMIT 1
	)
	UNION ALL
	SELECT il.label, il.issue_id FROM choices prev JOIN issue_labels il ON il.rowid = (
		SELECT il.rowid FROM issue_labels il JOIN issues i ON i.id = il.issue_id JOIN projects p ON p.id = i.project_id
		WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?1 AND il.label > prev.value
		ORDER BY il.label LIMIT 1
	)
	LIMIT ?2
) SELECT value, issue_id FROM choices ORDER BY value`

func appendUIReferenceIssueScopeSQLite(statement string, args []any, issueIDs []int64) (string, []any) {
	predicate, scopeArgs := uiSQLiteIssueAllowlist("i.id", issueIDs)
	if predicate != "" {
		statement += " AND " + predicate
	}
	return statement, append(args, scopeArgs...)
}

type uiQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func maxUIEventID(ctx context.Context, queryer uiQueryer) (int64, error) {
	var cursor int64
	if err := queryer.QueryRowContext(ctx, db.UIEventCursorSQL).Scan(&cursor); err != nil {
		return 0, fmt.Errorf("read UI event cursor: %w", err)
	}
	return cursor, nil
}

func readUIProjects(
	ctx context.Context, tx *sql.Tx, inboxUID string, onStatsRead func(),
) ([]db.UIProject, map[int64]string, error) {
	projects, projectNames, err := readUIProjectRows(ctx, tx, inboxUID)
	if err != nil {
		return nil, nil, err
	}
	if onStatsRead != nil {
		onStatsRead()
	}
	stats, err := readUIProjectStats(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	for idx := range projects {
		projects[idx].Stats = stats[projects[idx].Project.ID]
	}
	return projects, projectNames, nil
}

func readUIProjectRows(ctx context.Context, tx *sql.Tx, inboxUID string) ([]db.UIProject, map[int64]string, error) {
	args := []any{db.SystemProjectName}
	statement := projectSelect + ` WHERE deleted_at IS NULL AND name <> ?`
	// #nosec G202 -- Authorization predicates use fixed SQL identifiers and generated placeholders; all identities remain bound values.
	statement += " AND " + authorizedProjectPredicate(ctx, "uid", &args) + ` ORDER BY name ASC`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("read UI projects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	projects := []db.UIProject{}
	projectNames := make(map[int64]string)
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, nil, err
		}
		db.OverlayLocalInboxMetadata(&project, inboxUID)
		projectNames[project.ID] = project.Name
		projects = append(projects, db.UIProject{Project: project})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate UI projects: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("close UI projects: %w", err)
	}
	return projects, projectNames, nil
}

func readUIProjectNames(ctx context.Context, tx *sql.Tx) (map[int64]string, error) {
	args := []any{db.SystemProjectName}
	// #nosec G202 -- Authorization predicates use fixed SQL identifiers and generated placeholders; all identities remain bound values.
	statement := `SELECT id, name FROM projects WHERE deleted_at IS NULL AND name <> ? AND ` + authorizedProjectPredicate(ctx, "uid", &args) + ` ORDER BY name`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI project names: %w", err)
	}
	defer func() { _ = rows.Close() }()
	projectNames := make(map[int64]string)
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("scan UI project name: %w", err)
		}
		projectNames[id] = name
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate UI project names: %w", err)
	}
	return projectNames, nil
}

func readUIProjectStats(ctx context.Context, tx *sql.Tx) (map[int64]db.ProjectStats, error) {
	args := []any{db.SystemProjectName}
	predicate := authorizedProjectPredicate(ctx, "p.uid", &args)
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id,
			COUNT(i.id) FILTER (WHERE i.status = 'open'),
			COUNT(i.id) FILTER (WHERE i.status = 'closed'),
			(SELECT e.created_at FROM events e WHERE e.project_id = p.id ORDER BY e.id DESC LIMIT 1)
		FROM projects p
		LEFT JOIN issues i ON i.project_id = p.id AND i.deleted_at IS NULL
		WHERE p.deleted_at IS NULL AND p.name <> ? AND `+predicate+`
		GROUP BY p.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI project stats: %w", err)
	}
	defer func() { _ = rows.Close() }()
	statsByProject := make(map[int64]db.ProjectStats)
	for rows.Next() {
		var projectID int64
		var stats db.ProjectStats
		var lastEventAt sql.NullTime
		if err := rows.Scan(&projectID, &stats.Open, &stats.Closed, &lastEventAt); err != nil {
			return nil, fmt.Errorf("scan UI project stats: %w", err)
		}
		if lastEventAt.Valid {
			stats.LastEventAt = &lastEventAt.Time
		}
		statsByProject[projectID] = stats
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate UI project stats: %w", err)
	}
	return statsByProject, nil
}

func readUIIssues(
	ctx context.Context,
	tx *sql.Tx,
	query db.UISnapshotQuery,
	projectNames map[int64]string,
	inboxUID string,
) ([]db.UIIssue, *int, error) {
	statement := scheduledIssueSelect + ` WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?`
	args := []any{db.SystemProjectName}
	statement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	if query.ProjectUID != "" {
		statement += ` AND p.uid = ?`
		args = append(args, query.ProjectUID)
	}
	allowPredicate, allowArgs := uiSQLiteIssueAllowlist(`i.id`, query.AllowedIssueIDs)
	if allowPredicate != "" {
		statement += ` AND ` + allowPredicate
		args = append(args, allowArgs...)
	}
	statuses := uiFilterValues(query.Statuses, query.Status)
	if len(statuses) == 0 {
		switch query.View {
		case "all-open", "inbox", "today", "upcoming", "delegated", "deadlines":
			statuses = []string{"open"}
		case "logbook":
			statuses = []string{"closed"}
		}
	}
	filterReadySchedules := false
	filterCalendarSchedules := query.View == "today" || query.View == "upcoming" || query.View == "deadlines"
	filterDelegated := query.View == "delegated"
	readyRequested := false
	if len(statuses) > 0 && !slices.Contains(statuses, "all") {
		statusPredicates := []string{}
		persistedStatuses := []string{}
		for _, status := range statuses {
			if status == "ready" {
				readyRequested = true
				statusPredicates = append(statusPredicates, `(
					i.status = 'open'
					AND COALESCE(json_extract(i.metadata, '$.someday'), 0) != 1
					AND NOT EXISTS (
						SELECT 1 FROM links ready_link
						JOIN issues blocker ON blocker.id = ready_link.from_issue_id
						JOIN projects blocker_project ON blocker_project.id = blocker.project_id
						WHERE ready_link.type = 'blocks' AND ready_link.to_issue_id = i.id
						AND `+authorizedLinkPredicate(ctx, "ready_link.", &args)+`
						AND blocker.status = 'open' AND blocker.deleted_at IS NULL
						AND blocker_project.deleted_at IS NULL
					)
				)`)
			} else {
				persistedStatuses = append(persistedStatuses, status)
			}
		}
		filterReadySchedules = readyRequested && !slices.Contains(persistedStatuses, "open")
		if len(persistedStatuses) > 0 {
			statusPredicates = append(statusPredicates, `i.status IN (`+uiSQLitePlaceholders(len(persistedStatuses))+`)`)
			for _, status := range persistedStatuses {
				args = append(args, status)
			}
		}
		statement += ` AND (` + strings.Join(statusPredicates, " OR ") + `)`
	}
	readyAt := time.Now()
	if readyRequested && query.ReadyAt != "" {
		var err error
		readyAt, err = time.Parse(time.RFC3339Nano, query.ReadyAt)
		if err != nil {
			return nil, nil, fmt.Errorf("parse UI ready_at: %w", err)
		}
	}
	switch query.View {
	case "inbox":
		if inboxUID == "" {
			statement += ` AND 1 = 0`
		} else {
			statement += ` AND p.uid = ?`
			args = append(args, inboxUID)
		}
	case "today":
		statement += ` AND (json_extract(i.metadata, '$.scheduled_on') IS NOT NULL` +
			` OR json_extract(i.metadata, '$.deadline_on') IS NOT NULL)`
	case "upcoming":
		statement += ` AND json_extract(i.metadata, '$.scheduled_on') IS NOT NULL`
	case "delegated":
		statement += ` AND json_type(i.metadata, '$.teammate') = 'text'`
	case "deadlines":
		statement += ` AND json_extract(i.metadata, '$.deadline_on') IS NOT NULL`
	}
	owners := uiFilterValues(query.Owners, query.Owner)
	if len(owners) > 0 {
		statement += ` AND i.owner IN (` + uiSQLitePlaceholders(len(owners)) + `)`
		for _, owner := range owners {
			args = append(args, owner)
		}
		if readyRequested {
			statement += ` AND (i.assignment_expires_on IS NULL OR i.assignment_expires_on > ?)`
			args = append(args, readyAt.UTC().Format(sqliteTimeFormat))
		}
	}
	labels := uiFilterValues(query.Labels, query.Label)
	if len(labels) > 0 {
		// #nosec G202 -- the dynamic fragment contains only count-derived ? placeholders; values stay bound.
		statement += ` AND EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label IN (` +
			uiSQLitePlaceholders(len(labels)) + `))`
		for _, label := range labels {
			args = append(args, strings.ToLower(label))
		}
	}
	if words := db.FoldSearchWords(query.Text); len(words) > 0 {
		encoded, _ := json.Marshal(words)
		args = append(args, string(encoded), textmatch.Fold(query.Text))
		predicate := `NOT EXISTS (
			SELECT 1 FROM json_each(?) AS word
			WHERE NOT kata_contains(i.title, word.value)
				AND NOT kata_contains(i.body, word.value)
				AND NOT kata_contains(i.short_id, word.value)
				AND NOT (instr(word.value, '#' || i.short_id) > 0
					AND kata_contains(p.name || '#' || i.short_id, word.value))
				AND NOT (instr(?, kata_fold(p.name) || '#' || i.short_id) > 0
					AND instr(' ' || kata_fold(p.name) || ' ', ' ' || word.value || ' ') > 0)
				AND NOT EXISTS (
					SELECT 1 FROM comments c
					WHERE c.issue_id = i.id AND kata_contains(c.body, word.value)
				)
		)`
		if len(query.TextMatchIDs) > 0 {
			matchPredicate, matchArgs := uiSQLiteIssueAllowlist(`i.id`, query.TextMatchIDs)
			predicate += ` OR ` + matchPredicate
			args = append(args, matchArgs...)
		}
		statement += ` AND (` + predicate + `)`
	}
	if len(query.Relationships) > 0 {
		predicates := uiSQLiteRelationshipPredicates(ctx, query.Relationships, &args)
		// #nosec G202 -- predicates are selected from fixed SQL fragments; relationship values are not interpolated.
		statement += ` AND (` + strings.Join(predicates, " OR ") + `)`
	}
	limit := min(query.Limit, 1000)
	postFiltered := filterReadySchedules || filterCalendarSchedules || filterDelegated
	scan := func(statement string, args []any, limit int) ([]db.UIIssue, error) {
		rows, err := tx.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, fmt.Errorf("read UI issues: %w", err)
		}
		defer func() { _ = rows.Close() }()
		issues := []db.UIIssue{}
		for rows.Next() {
			issue, recurrenceTimezone, err := scanScheduledIssue(ctx, rows)
			if err != nil {
				return nil, err
			}
			if readyRequested && issue.AssignmentExpiresOn != nil && !issue.AssignmentExpiresOn.After(readyAt) {
				issue.Owner = nil
				issue.AssignmentExpiresOn = nil
			}
			if filterReadySchedules && issue.Status == "open" {
				due, err := metadata.ScheduledOnDue(
					string(issue.Metadata), readyAt,
					scheduleDefaultTimezone(recurrenceTimezone, query.DefaultTimezone),
				)
				if err != nil {
					return nil, fmt.Errorf("read UI issue %s schedule: %w", issue.UID, err)
				}
				if !due {
					continue
				}
			}
			if filterDelegated {
				if _, ok := db.IssueTeammate(issue.Metadata); !ok {
					continue
				}
			}
			scheduledOnDate, deadlineOnDate, matches, err := db.MatchUICalendarView(
				string(issue.Metadata), query,
				scheduleDefaultTimezone(recurrenceTimezone, query.DefaultTimezone),
			)
			if err != nil {
				return nil, fmt.Errorf("read UI issue %s calendar schedule: %w", issue.UID, err)
			}
			if !matches {
				continue
			}
			uiIssue := makeUIIssue(issue, projectNames[issue.ProjectID], nil)
			uiIssue.ScheduledOnDate = scheduledOnDate
			uiIssue.DeadlineOnDate = deadlineOnDate
			issues = append(issues, uiIssue)
			if limit > 0 && len(issues) == limit {
				break
			}
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate UI issues: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close UI issues: %w", err)
		}
		return issues, nil
	}
	var issues []db.UIIssue
	var closedTotal *int
	if query.ClosedLimit > 0 && !postFiltered {
		// Open issues stay unbounded; closed issues come back one page at a
		// time, newest close first, with a count of every matching closed
		// issue from the same read transaction.
		openStatement := statement + ` AND i.status <> 'closed' ORDER BY i.updated_at DESC, i.id DESC`
		openArgs := slices.Clone(args)
		if limit > 0 {
			openStatement += ` LIMIT ?`
			openArgs = append(openArgs, limit)
		}
		var err error
		issues, err = scan(openStatement, openArgs, limit)
		if err != nil {
			return nil, nil, err
		}
		closedStatement := statement + ` AND i.status = 'closed'`
		closedPage, err := scan(
			// Imports keep Go's time text form, so order by instant, not text.
			closedStatement+` ORDER BY `+instantKeySQL("i", "closed_at")+` DESC, i.id DESC LIMIT ?`,
			append(slices.Clone(args), query.ClosedLimit), query.ClosedLimit,
		)
		if err != nil {
			return nil, nil, err
		}
		issues = append(issues, closedPage...)
		var total int
		// #nosec G202 -- closedStatement holds only fixed SQL fragments and ? placeholders; values stay bound.
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+closedStatement+`)`, args...).Scan(&total); err != nil {
			return nil, nil, fmt.Errorf("count UI closed issues: %w", err)
		}
		closedTotal = &total
	} else {
		statement += ` ORDER BY i.updated_at DESC, i.id DESC`
		if limit > 0 && !postFiltered {
			statement += ` LIMIT ?`
			args = append(args, limit)
		}
		// Rows filtered in Go skip the SQL page. With a closed limit, read every
		// match so the open limit cannot stop the scan before closed issues are
		// paged and counted, then page both here.
		scanLimit := limit
		if query.ClosedLimit > 0 {
			scanLimit = 0
		}
		var err error
		issues, err = scan(statement, args, scanLimit)
		if err != nil {
			return nil, nil, err
		}
		if query.ClosedLimit > 0 {
			var total int
			issues, total = db.PageClosedUIIssues(issues, limit, query.ClosedLimit)
			closedTotal = &total
		}
	}
	if err := readUILabelsForIssues(ctx, tx, issues); err != nil {
		return nil, nil, err
	}
	if err := readUICommentCounts(ctx, tx, issues); err != nil {
		return nil, nil, err
	}
	return issues, closedTotal, nil
}

const uiLabelBatchSize = 500

func readUILabelsForIssues(ctx context.Context, tx *sql.Tx, issues []db.UIIssue) error {
	indexByID := make(map[int64]int, len(issues))
	for idx := range issues {
		issues[idx].Labels = []string{}
		indexByID[issues[idx].ID] = idx
	}
	for start := 0; start < len(issues); start += uiLabelBatchSize {
		end := min(start+uiLabelBatchSize, len(issues))
		args := make([]any, 0, end-start)
		for idx := start; idx < end; idx++ {
			args = append(args, issues[idx].ID)
		}
		// #nosec G202 -- the dynamic fragment contains only count-derived ? placeholders; values stay bound.
		statement := `SELECT issue_id, label FROM issue_labels WHERE issue_id IN (` +
			uiSQLitePlaceholders(end-start) + `) ORDER BY issue_id, label`
		rows, err := tx.QueryContext(ctx, statement, args...)
		if err != nil {
			return fmt.Errorf("read UI label batch: %w", err)
		}
		for rows.Next() {
			var issueID int64
			var label string
			if err := rows.Scan(&issueID, &label); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan UI label batch: %w", err)
			}
			idx, ok := indexByID[issueID]
			if ok {
				issues[idx].Labels = append(issues[idx].Labels, label)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate UI label batch: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close UI label batch: %w", err)
		}
	}
	return nil
}

// readUICommentCounts fills each collection issue's comment count in batches.
func readUICommentCounts(ctx context.Context, tx *sql.Tx, issues []db.UIIssue) error {
	indexByID := make(map[int64]int, len(issues))
	for idx := range issues {
		indexByID[issues[idx].ID] = idx
	}
	for start := 0; start < len(issues); start += uiLabelBatchSize {
		end := min(start+uiLabelBatchSize, len(issues))
		args := make([]any, 0, end-start)
		for idx := start; idx < end; idx++ {
			args = append(args, issues[idx].ID)
		}
		// #nosec G202 -- the dynamic fragment contains only count-derived ? placeholders; values stay bound.
		statement := `SELECT issue_id, COUNT(*) FROM comments WHERE issue_id IN (` +
			uiSQLitePlaceholders(end-start) + `) GROUP BY issue_id`
		rows, err := tx.QueryContext(ctx, statement, args...)
		if err != nil {
			return fmt.Errorf("read UI comment counts: %w", err)
		}
		for rows.Next() {
			var issueID, count int64
			if err := rows.Scan(&issueID, &count); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan UI comment counts: %w", err)
			}
			if idx, ok := indexByID[issueID]; ok {
				issues[idx].CommentCount = count
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate UI comment counts: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close UI comment counts: %w", err)
		}
	}
	return nil
}

func uiFilterValues(values []string, single string) []string {
	if len(values) > 0 {
		return values
	}
	if single != "" {
		return []string{single}
	}
	return nil
}

// uiSQLiteIssueAllowlist renders the scoped authorization candidate set as a
// column predicate. nil means the caller is unrestricted (no predicate); a
// non-nil slice restricts the column to its members, failing closed when
// empty.
func uiSQLiteIssueAllowlist(column string, issueIDs []int64) (string, []any) {
	if issueIDs == nil {
		return "", nil
	}
	if len(issueIDs) == 0 {
		return `1 = 0`, nil
	}
	encoded, _ := json.Marshal(issueIDs)
	return column + ` IN (SELECT value FROM json_each(?))`, []any{string(encoded)}
}

func uiSQLitePlaceholders(count int) string {
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

// uiSQLiteRelationshipPredicates renders each requested relationship filter
// as an EXISTS over the `relation` links alias. Every predicate carries the
// caller's endpoint authorization, appending its bindings to args in order.
func uiSQLiteRelationshipPredicates(ctx context.Context, relationships []string, args *[]any) []string {
	predicates := make([]string, 0, len(relationships))
	for _, relationship := range relationships {
		var predicate string
		switch relationship {
		case "parent":
			predicate = `EXISTS (SELECT 1 FROM links relation JOIN issues peer ON peer.id = relation.to_issue_id JOIN projects peer_project ON peer_project.id = peer.project_id WHERE relation.type = 'parent' AND relation.from_issue_id = i.id AND peer.deleted_at IS NULL AND peer_project.deleted_at IS NULL AND `
		case "child":
			predicate = `EXISTS (SELECT 1 FROM links relation JOIN issues peer ON peer.id = relation.from_issue_id JOIN projects peer_project ON peer_project.id = peer.project_id WHERE relation.type = 'parent' AND relation.to_issue_id = i.id AND peer.deleted_at IS NULL AND peer_project.deleted_at IS NULL AND `
		case "blocks":
			predicate = `EXISTS (SELECT 1 FROM links relation JOIN issues peer ON peer.id = relation.to_issue_id JOIN projects peer_project ON peer_project.id = peer.project_id WHERE relation.type = 'blocks' AND relation.from_issue_id = i.id AND peer.deleted_at IS NULL AND peer_project.deleted_at IS NULL AND `
		case "blocked_by":
			predicate = `EXISTS (SELECT 1 FROM links relation JOIN issues peer ON peer.id = relation.from_issue_id JOIN projects peer_project ON peer_project.id = peer.project_id WHERE relation.type = 'blocks' AND relation.to_issue_id = i.id AND peer.deleted_at IS NULL AND peer_project.deleted_at IS NULL AND `
		case "related":
			predicate = `EXISTS (SELECT 1 FROM links relation JOIN issues source ON source.id = relation.from_issue_id JOIN projects source_project ON source_project.id = source.project_id JOIN issues target ON target.id = relation.to_issue_id JOIN projects target_project ON target_project.id = target.project_id WHERE relation.type = 'related' AND (relation.from_issue_id = i.id OR relation.to_issue_id = i.id) AND source.deleted_at IS NULL AND target.deleted_at IS NULL AND source_project.deleted_at IS NULL AND target_project.deleted_at IS NULL AND `
		default:
			continue
		}
		predicates = append(predicates, predicate+authorizedLinkPredicate(ctx, "relation.", args)+`)`)
	}
	return predicates
}

func readUIIssueByUID(
	ctx context.Context, tx *sql.Tx, issueUID string, projectNames map[int64]string, allowedIssueIDs []int64,
) (db.UIIssue, string, error) {
	statement := scheduledIssueSelect + ` WHERE i.uid = ? AND i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?`
	statement, args := appendUIReferenceIssueScopeSQLite(statement, []any{issueUID, db.SystemProjectName}, allowedIssueIDs)
	statement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	issue, recurrenceTimezone, err := scanScheduledIssue(ctx, tx.QueryRowContext(ctx, statement, args...))
	if err != nil {
		return db.UIIssue{}, "", err
	}
	labels, err := readUILabelStrings(ctx, tx, issue.ID)
	if err != nil {
		return db.UIIssue{}, "", err
	}
	return makeUIIssue(issue, projectNames[issue.ProjectID], labels), recurrenceTimezone, nil
}

func readUISelectedState(ctx context.Context, tx *sql.Tx, issueUID string) (string, error) {
	args := []any{issueUID}
	predicate := authorizedProjectPredicate(ctx, "p.uid", &args)
	var archived int
	err := tx.QueryRowContext(ctx, `
		SELECT CASE WHEN i.deleted_at IS NOT NULL OR p.deleted_at IS NOT NULL THEN 1 ELSE 0 END
		FROM issues i JOIN projects p ON p.id = i.project_id
		WHERE i.uid = ? AND `+predicate, args...).Scan(&archived)
	if errors.Is(err, sql.ErrNoRows) {
		return "missing", nil
	}
	if err != nil {
		return "", fmt.Errorf("read selected UI state: %w", err)
	}
	if archived == 1 {
		return "archived", nil
	}
	return "missing", nil
}

func makeUIIssue(issue db.Issue, projectName string, labels []string) db.UIIssue {
	if labels == nil {
		labels = []string{}
	}
	return db.UIIssue{
		Issue: issue, ProjectName: projectName,
		QualifiedID: projectName + "#" + issue.ShortID, Labels: labels,
	}
}

func readUILabelStrings(ctx context.Context, tx *sql.Tx, issueID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT label FROM issue_labels WHERE issue_id = ? ORDER BY label`, issueID)
	if err != nil {
		return nil, fmt.Errorf("read UI labels: %w", err)
	}
	defer func() { _ = rows.Close() }()
	labels := []string{}
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, fmt.Errorf("scan UI label: %w", err)
		}
		labels = append(labels, label)
	}
	return labels, rows.Err()
}

func readUIIssueLabels(ctx context.Context, tx *sql.Tx, issueID int64) ([]db.IssueLabel, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT issue_id, label, author, created_at
		FROM issue_labels WHERE issue_id = ? ORDER BY label`, issueID)
	if err != nil {
		return nil, fmt.Errorf("read selected UI labels: %w", err)
	}
	defer func() { _ = rows.Close() }()
	labels := []db.IssueLabel{}
	for rows.Next() {
		var label db.IssueLabel
		if err := rows.Scan(&label.IssueID, &label.Label, &label.Author, &label.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan selected UI label: %w", err)
		}
		labels = append(labels, label)
	}
	return labels, rows.Err()
}

func readUILinksForIssue(ctx context.Context, tx *sql.Tx, issueID int64, allowedIssueIDs []int64) ([]db.UILink, error) {
	statement := uiLinkSelect + `
		WHERE (l.from_issue_id = ? OR l.to_issue_id = ?)
		AND fi.deleted_at IS NULL AND fp.deleted_at IS NULL
		AND ti.deleted_at IS NULL AND tp.deleted_at IS NULL`
	args := []any{issueID, issueID}
	fromPredicate, fromArgs := uiSQLiteIssueAllowlist(`l.from_issue_id`, allowedIssueIDs)
	if fromPredicate != "" {
		statement += ` AND ` + fromPredicate
		args = append(args, fromArgs...)
	}
	toPredicate, toArgs := uiSQLiteIssueAllowlist(`l.to_issue_id`, allowedIssueIDs)
	if toPredicate != "" {
		statement += ` AND ` + toPredicate // #nosec G202 -- the predicate contains only a fixed column name and count-derived ? placeholders; values stay bound.
		args = append(args, toArgs...)
	}
	// #nosec G202 -- Authorization predicates use fixed SQL identifiers and generated placeholders; all identities remain bound values.
	statement += " AND " + authorizedLinkPredicate(ctx, "l.", &args)
	statement += ` ORDER BY l.id`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read selected UI links: %w", err)
	}
	links, err := collectUIDetailedLinks(rows)
	if err != nil {
		return nil, err
	}
	if err := addUILinkTitles(ctx, tx, links); err != nil {
		return nil, err
	}
	db.RecordExposedUILinks(ctx, links)
	return links, nil
}

// addUILinkTitles names both ends of links the caller is already authorized to
// read.
func addUILinkTitles(ctx context.Context, tx *sql.Tx, links []db.UILink) error {
	if len(links) == 0 {
		return nil
	}
	predicate, args := uiSQLiteIssueAllowlist("id", db.UILinkEndpointIDs(links))
	rows, err := tx.QueryContext(ctx, `SELECT id, title FROM issues WHERE `+predicate, args...) // #nosec G202 -- the predicate uses a fixed column name and one bound value.
	if err != nil {
		return fmt.Errorf("read UI link titles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	titles := map[int64]string{}
	for rows.Next() {
		var id int64
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			return fmt.Errorf("scan UI link title: %w", err)
		}
		titles[id] = title
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read UI link titles: %w", err)
	}
	db.SetUILinkTitles(links, titles)
	return nil
}

func readUIRecurrences(ctx context.Context, tx *sql.Tx, projectUID string) ([]db.Recurrence, error) {
	statement := "SELECT " + recurrenceListFields +
		` FROM recurrences r JOIN projects p ON p.id = r.project_id
		 WHERE r.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?`
	args := []any{db.SystemProjectName}
	// #nosec G202 -- Authorization predicates use fixed SQL identifiers and generated placeholders; all identities remain bound values.
	statement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	if projectUID != "" {
		statement += ` AND p.uid = ?`
		args = append(args, projectUID)
	}
	statement += ` ORDER BY r.created_at DESC, r.id DESC`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI recurrences: %w", err)
	}
	defer func() { _ = rows.Close() }()
	recurrences := []db.Recurrence{}
	for rows.Next() {
		recurrence, err := scanRecurrence(rows)
		if err != nil {
			return nil, err
		}
		recurrences = append(recurrences, recurrence)
	}
	return recurrences, rows.Err()
}

func readUIHistory(ctx context.Context, tx *sql.Tx, issueUID string) ([]db.Event, error) {
	args := []any{issueUID, issueUID}
	// #nosec G202 -- Authorization predicates use fixed SQL identifiers and generated placeholders; all identities remain bound values.
	statement := `SELECT e.id, e.uid, e.origin_instance_uid, e.project_id, p.uid, e.project_name,
		e.issue_id, e.issue_uid, i.short_id, e.related_issue_id, e.related_issue_uid, ri.short_id,
		e.type, e.actor, e.payload, e.hlc_physical_ms, e.hlc_counter, e.content_hash, e.created_at
		FROM events e
		JOIN projects p ON p.id = e.project_id
		LEFT JOIN issues i ON i.id = e.issue_id OR (e.issue_id IS NULL AND e.issue_uid IS NOT NULL AND i.uid = e.issue_uid)
		LEFT JOIN issues ri ON ri.id = e.related_issue_id OR (e.related_issue_id IS NULL AND e.related_issue_uid IS NOT NULL AND ri.uid = e.related_issue_uid)
		WHERE (e.issue_uid = ? OR e.related_issue_uid = ?) AND ` + authorizedEventPredicate(ctx, &args) + ` ORDER BY e.id DESC LIMIT 500`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI history: %w", err)
	}
	history := []db.Event{}
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		history = append(history, event)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	filtered := make([]db.Event, 0, len(history))
	lookup := eventIssueLookup(ctx, tx)
	for _, event := range history {
		reset, err := lookup.RequiresProjectScopeReset(ctx, event)
		if err != nil {
			return nil, fmt.Errorf("check UI history project scope: %w", err)
		}
		if reset {
			continue
		}
		filtered = append(filtered, event)
	}
	return filtered, nil
}

func readUIGraphLinks(ctx context.Context, tx *sql.Tx, issues []db.UIIssue) ([]db.UILink, error) {
	if len(issues) == 0 {
		return []db.UILink{}, nil
	}
	ids := make([]int64, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	fromSet, fromSetArgs := uiSQLiteIssueAllowlist("l.from_issue_id", ids)
	// Use the destination as a filter so SQLite doesn't probe the composite
	// index for every pair of issue IDs. Both operands remain integers.
	toSet, toSetArgs := uiSQLiteIssueAllowlist("+l.to_issue_id", ids)
	args := append(fromSetArgs, toSetArgs...)
	rows, err := tx.QueryContext(ctx, uiLinkSelect+` WHERE `+fromSet+` AND `+toSet+` ORDER BY l.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI graph links: %w", err)
	}
	links, err := collectUIDetailedLinks(rows)
	if err != nil {
		return nil, err
	}
	db.RecordExposedUILinks(ctx, links)
	return links, nil
}

func readUIGraphUnresolved(
	ctx context.Context, tx *sql.Tx, issues []db.UIIssue,
) ([]db.UIGraphEdge, []db.UIGraphUnresolvedRef, error) {
	// A missing endpoint has no current project to authorize. Only owner
	// diagnostics may expose its retained UID.
	_, restricted := db.AuthorizedProjects(ctx)
	if len(issues) == 0 || restricted {
		return []db.UIGraphEdge{}, []db.UIGraphUnresolvedRef{}, nil
	}
	visible := make(map[int64]struct{}, len(issues))
	ids := make([]int64, 0, len(issues))
	for _, issue := range issues {
		visible[issue.ID] = struct{}{}
		ids = append(ids, issue.ID)
	}
	fromSet, fromSetArgs := uiSQLiteIssueAllowlist("from_issue_id", ids)
	toSet, toSetArgs := uiSQLiteIssueAllowlist("to_issue_id", ids)
	args := append(fromSetArgs, toSetArgs...)
	rows, err := tx.QueryContext(ctx, linkSelect+` WHERE `+fromSet+` OR `+toSet+` ORDER BY id`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("read unresolved UI graph links: %w", err)
	}
	links, err := collectUILinks(rows)
	if err != nil {
		return nil, nil, err
	}
	outside := []int64{}
	for _, link := range links {
		for _, id := range []int64{link.FromIssueID, link.ToIssueID} {
			if _, ok := visible[id]; !ok {
				outside = append(outside, id)
			}
		}
	}
	existing, err := readUIExistingIssueIDs(ctx, tx, outside)
	if err != nil {
		return nil, nil, err
	}
	edges := []db.UIGraphEdge{}
	refs := []db.UIGraphUnresolvedRef{}
	for _, link := range links {
		fromID, toID := link.FromIssueID, link.ToIssueID
		fromUID, toUID := link.FromIssueUID, link.ToIssueUID
		if link.Type == "parent" {
			fromID, toID = toID, fromID
			fromUID, toUID = toUID, fromUID
		}
		_, fromVisible := visible[fromID]
		_, toVisible := visible[toID]
		if fromVisible == toVisible {
			continue
		}
		missingID, missingUID, side, otherUID := fromID, fromUID, "from", toUID
		if fromVisible {
			missingID, missingUID, side, otherUID = toID, toUID, "to", fromUID
		}
		if _, ok := existing[missingID]; ok {
			continue
		}
		edges = append(edges, db.UIGraphEdge{
			FromUID: fromUID, ToUID: toUID, Kind: link.Type, Layout: true,
		})
		refs = append(refs, db.UIGraphUnresolvedRef{
			UID: missingUID, Side: side, Kind: link.Type, OtherUID: otherUID,
		})
	}
	return edges, refs, nil
}

// readUIExistingIssueIDs returns which of issueIDs still have an issue row,
// deleted or not.
func readUIExistingIssueIDs(ctx context.Context, tx *sql.Tx, issueIDs []int64) (map[int64]struct{}, error) {
	existing := make(map[int64]struct{}, len(issueIDs))
	if len(issueIDs) == 0 {
		return existing, nil
	}
	set, args := uiSQLiteIssueAllowlist("id", issueIDs)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM issues WHERE `+set, args...) // #nosec G202 -- the predicate contains only a fixed column name and a generated placeholder; values stay bound.
	if err != nil {
		return nil, fmt.Errorf("check unresolved UI graph endpoints: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan unresolved UI graph endpoint: %w", err)
		}
		existing[id] = struct{}{}
	}
	return existing, rows.Err()
}

func readUICollectionLinks(
	ctx context.Context, tx *sql.Tx, issues []db.UIIssue, allowedIssueIDs []int64,
	onDetailRead func(),
) ([]db.UILink, error) {
	if len(issues) == 0 {
		return []db.UILink{}, nil
	}
	ids := make([]int64, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	fromSet, fromSetArgs := uiSQLiteIssueAllowlist("l.from_issue_id", ids)
	toSet, toSetArgs := uiSQLiteIssueAllowlist("l.to_issue_id", ids)
	args := append(fromSetArgs, toSetArgs...)
	statement := uiLinkSelect + ` WHERE (` + fromSet + ` OR ` + toSet + `)
		AND fi.deleted_at IS NULL AND fp.deleted_at IS NULL
		AND ti.deleted_at IS NULL AND tp.deleted_at IS NULL` // #nosec G202 -- endpoint predicates use fixed column names and bound issue ID sets.
	fromPredicate, fromArgs := uiSQLiteIssueAllowlist(`l.from_issue_id`, allowedIssueIDs)
	if fromPredicate != "" {
		statement += ` AND ` + fromPredicate
		args = append(args, fromArgs...)
	}
	toPredicate, toArgs := uiSQLiteIssueAllowlist(`l.to_issue_id`, allowedIssueIDs)
	if toPredicate != "" {
		statement += ` AND ` + toPredicate
		args = append(args, toArgs...)
	}
	statement += " AND " + authorizedLinkPredicate(ctx, "l.", &args)
	statement += ` ORDER BY l.id`
	if onDetailRead != nil {
		onDetailRead()
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI collection links: %w", err)
	}
	links, err := collectUIDetailedLinks(rows)
	if err != nil {
		return nil, err
	}
	db.RecordExposedUILinks(ctx, links)
	return links, nil
}

const uiLinkSelect = `SELECT l.id, l.from_issue_id, l.from_issue_uid,
	l.to_issue_id, l.to_issue_uid, l.type, l.author, l.created_at,
	fp.name, fi.short_id, fi.status, tp.name, ti.short_id, ti.status
	FROM links l
	JOIN issues fi ON fi.id = l.from_issue_id
	JOIN projects fp ON fp.id = fi.project_id
	JOIN issues ti ON ti.id = l.to_issue_id
	JOIN projects tp ON tp.id = ti.project_id`

func collectUIDetailedLinks(rows *sql.Rows) ([]db.UILink, error) {
	defer func() { _ = rows.Close() }()
	links := []db.UILink{}
	for rows.Next() {
		var link db.UILink
		var fromProject, fromShort, toProject, toShort string
		if err := rows.Scan(
			&link.ID, &link.FromIssueID, &link.FromIssueUID,
			&link.ToIssueID, &link.ToIssueUID, &link.Type, &link.Author, &link.CreatedAt,
			&fromProject, &fromShort, &link.FromStatus, &toProject, &toShort, &link.ToStatus,
		); err != nil {
			return nil, fmt.Errorf("scan detailed UI link: %w", err)
		}
		link.FromQualifiedID = fromProject + "#" + fromShort
		link.ToQualifiedID = toProject + "#" + toShort
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return links, rows.Close()
}

func collectUILinks(rows *sql.Rows) ([]db.Link, error) {
	defer func() { _ = rows.Close() }()
	links := []db.Link{}
	for rows.Next() {
		link, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close UI links: %w", err)
	}
	return links, nil
}

func readUIReferenceScope(
	ctx context.Context, tx *sql.Tx, issueUIDs []string,
) ([]string, []int64, error) {
	if len(issueUIDs) == 0 {
		return []string{}, []int64{}, nil
	}
	statement := `SELECT i.uid, i.project_id
		FROM issues i JOIN projects p ON p.id = i.project_id
		WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?
		AND i.uid IN (` + uiSQLitePlaceholders(len(issueUIDs)) + `)
		ORDER BY i.uid` // #nosec G202 -- only SQL placeholders are constructed.
	args := make([]any, 0, len(issueUIDs)+1)
	args = append(args, db.SystemProjectName)
	for _, issueUID := range issueUIDs {
		args = append(args, issueUID)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("read UI reference scope: %w", err)
	}
	defer func() { _ = rows.Close() }()
	resolvedUIDs := []string{}
	projectIDs := []int64{}
	for rows.Next() {
		var issueUID string
		var projectID int64
		if err := rows.Scan(&issueUID, &projectID); err != nil {
			return nil, nil, fmt.Errorf("scan UI reference scope: %w", err)
		}
		resolvedUIDs = append(resolvedUIDs, issueUID)
		if !slices.Contains(projectIDs, projectID) {
			projectIDs = append(projectIDs, projectID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate UI reference scope: %w", err)
	}
	slices.Sort(projectIDs)
	return resolvedUIDs, projectIDs, nil
}

func readUIReferenceIssues(
	ctx context.Context, tx *sql.Tx, query db.UIReferencesQuery, limit int,
) ([]db.UIIssueReference, error) {
	from := `issues i JOIN projects p ON p.id = i.project_id`
	if query.Query == "" && query.AllowedIssueIDs == nil && len(query.IssueUIDs) == 0 {
		// Keep project/short-ID index order when planner statistics are absent.
		from = `projects p CROSS JOIN issues i ON i.project_id = p.id`
	}
	statement := `SELECT i.id, i.project_id, i.uid, p.uid, p.name, i.short_id, i.title, i.status
		FROM ` + from + `
		WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> ?`
	args := []any{db.SystemProjectName}
	statement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	if query.ProjectUID != "" {
		statement += ` AND p.uid = ?`
		args = append(args, query.ProjectUID)
	}
	if query.Status != "" {
		statement += ` AND i.status = ?`
		args = append(args, query.Status)
	}
	statement, args = appendUIReferenceIssueScopeSQLite(statement, args, query.AllowedIssueIDs)
	if len(query.IssueUIDs) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(query.IssueUIDs)), ",")
		statement += ` AND i.uid IN (` + placeholders + `)` // #nosec G202 -- only SQL placeholders are constructed.
		for _, issueUID := range query.IssueUIDs {
			args = append(args, issueUID)
		}
	}
	words, phrase := db.FoldSearchWords(query.Query), textmatch.Fold(query.Query)
	const titleMatch = "kata_contains(i.title, ?)"
	const idMatch = `kata_contains(p.name || '#' || i.short_id, ?)`
	// Keep long pasted queries below SQLite's expression depth limit.
	if len(words) > 32 {
		encoded, _ := json.Marshal(words)
		statement += ` AND (NOT EXISTS (
			SELECT 1 FROM json_each(?) AS word WHERE NOT kata_contains(i.title, word.value)
		) OR ` + idMatch + `)`
		args = append(args, string(encoded), phrase)
	} else if len(words) > 0 {
		statement += " AND (" + titleMatch + strings.Repeat(" AND "+titleMatch, len(words)-1) + " OR " + idMatch + ")" // #nosec G202 -- only constant SQL and placeholders are concatenated.
		for _, word := range words {
			args = append(args, word)
		}
		args = append(args, phrase)
	}
	statement += " ORDER BY "
	if len(words) > 0 && phrase != words[0] {
		statement += "(" + titleMatch + " OR " + titleMatch + " OR " + idMatch + ") DESC, "
		args = append(args, phrase, strings.Join(strings.Fields(phrase), " "), phrase)
	}
	statement += `p.name, i.short_id LIMIT ?`
	args = append(args, limit)
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI issue references: %w", err)
	}
	defer func() { _ = rows.Close() }()
	issues := []db.UIIssueReference{}
	for rows.Next() {
		var issue db.UIIssueReference
		var issueID, projectID int64
		if err := rows.Scan(&issueID, &projectID, &issue.UID, &issue.ProjectUID, &issue.ProjectName,
			&issue.ShortID, &issue.Title, &issue.Status); err != nil {
			return nil, fmt.Errorf("scan UI issue reference: %w", err)
		}
		issue.QualifiedID = issue.ProjectName + "#" + issue.ShortID
		db.RecordExposedIssue(ctx, issueID)
		issues = append(issues, issue)
	}
	return issues, rows.Err()
}

// readUIReferenceSuggestions reads aggregate owner or label choices. Each row
// carries one representative contributing issue, MIN(i.id) for scoped callers.
// Unrestricted label choices use any visible contributor; their release check
// does not read the representative. Recording every contributor would be
// unbounded; one per choice is bounded by the limit and fails closed: if the
// representative moves out of the caller's projects mid-request the response
// is withheld, even when another visible issue still contributes the choice.
// That rare over-withholding is the accepted cost.
func readUIReferenceSuggestions(
	ctx context.Context, tx *sql.Tx, statement string, args ...any,
) ([]string, error) {
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI reference choices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	values := []string{}
	for rows.Next() {
		var value string
		var representativeID int64
		if err := rows.Scan(&value, &representativeID); err != nil {
			return nil, fmt.Errorf("scan UI reference choice: %w", err)
		}
		db.RecordExposedIssue(ctx, representativeID)
		values = append(values, value)
	}
	return values, rows.Err()
}
