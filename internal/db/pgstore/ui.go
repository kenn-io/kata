package pgstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"go.kenn.io/kit/search/textmatch"
)

var _ db.UIStore = (*Store)(nil)

// UIEventCursor returns the durable high-water mark used by browser validators.
func (s *Store) UIEventCursor(ctx context.Context) (int64, error) {
	return maxUIEventID(ctx, s.DB)
}

// ReadUISnapshot captures all projection rows and the cursor in one read-only
// repeatable-read transaction.
func (s *Store) ReadUISnapshot(ctx context.Context, query db.UISnapshotQuery) (db.UISnapshotData, error) {
	tx, err := s.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return db.UISnapshotData{}, fmt.Errorf("begin UI snapshot read: %w", mapSQLError(err, nil))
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
	inboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, true)
	if err != nil {
		return db.UISnapshotData{}, mapSQLError(err, nil)
	}
	projects := []db.UIProject{}
	var projectNames map[int64]string
	if reuseAuthority {
		projectNames, err = readUIProjectNames(ctx, tx)
	} else {
		projects, projectNames, err = readUIProjects(ctx, tx, inboxUID, s.uiProjectStatsRead)
	}
	if err != nil {
		return db.UISnapshotData{}, err
	}
	if s.uiReadStage != nil {
		if err := s.uiReadStage(ctx); err != nil {
			return db.UISnapshotData{}, fmt.Errorf("UI read stage: %w", err)
		}
	}
	data := db.UISnapshotData{
		Cursor: cursor, Projects: []db.UIProject{}, Issues: []db.UIIssue{},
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
		data.CollectionLinks, err = readUICollectionLinks(ctx, tx, data.Issues, query.AllowedIssueIDs, s.uiLinkDetailRead)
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
				func(n int) string { return fmt.Sprintf("$%d", n) },
				parseStoredTime,
				commentReplyTargetUIDExpr, db.PostgresCommentUIDExpr,
				strings.ReplaceAll(commentAttributionColumn, "comments.", "c."),
				allowedIssueIDsPredicate,
			)
			if err != nil {
				return db.UISnapshotData{}, err
			}
			for _, record := range data.CommentGraph.Comments {
				if record.Comment.IssueID == selected.ID {
					data.Comments = append(data.Comments, record.Comment)
				}
			}
			sortCommentsByCreatedAt(data.Comments)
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
		return db.UISnapshotData{}, fmt.Errorf("commit UI snapshot read: %w", mapSQLError(err, nil))
	}
	return data, nil
}

func readUIGraphIssues(
	ctx context.Context, tx *sql.Tx, query db.UISnapshotQuery,
	projectNames map[int64]string, sourceID int64,
) ([]db.UIIssue, error) {
	args := []any{sourceID, db.SystemProjectName}
	predicate := `i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> $2`
	predicate += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	if allow := uiPostgresIssueAllowlist(&args, `i.id`, query.AllowedIssueIDs); allow != "" {
		predicate += " AND " + allow
	}
	statement := `WITH RECURSIVE graph_reach(id) AS (
		SELECT $1::bigint
		UNION
		SELECT i.id FROM graph_reach r
		JOIN links l ON l.from_issue_id = r.id OR l.to_issue_id = r.id
		JOIN issues i ON i.id = CASE WHEN l.from_issue_id = r.id THEN l.to_issue_id ELSE l.from_issue_id END
		JOIN projects p ON p.id = i.project_id
		WHERE ` + predicate + `
	) ` + issueSelect + ` WHERE i.id IN (SELECT id FROM graph_reach) ORDER BY i.uid`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI graph issues: %w", mapSQLError(err, nil))
	}
	issues := []db.UIIssue{}
	for rows.Next() {
		issue, err := scanIssue(ctx, rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		issues = append(issues, makeUIIssue(issue, projectNames[issue.ProjectID], nil))
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate UI graph issues: %w", mapSQLError(err, nil))
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close UI graph issues: %w", mapSQLError(err, nil))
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
	args := []any{seedIDs, db.SystemProjectName}
	predicate := `i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> $2`
	predicate += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	if allow := uiPostgresIssueAllowlist(&args, `i.id`, query.AllowedIssueIDs); allow != "" {
		predicate += " AND " + allow
	}
	// #nosec G202 -- predicate holds fixed SQL fragments and placeholders; all values stay bound.
	statement := `WITH RECURSIVE descendants(id) AS (
		SELECT unnest($1::bigint[])
		UNION
		SELECT i.id FROM descendants d
		JOIN links l ON l.to_issue_id = d.id AND l.type = 'parent'
		JOIN issues i ON i.id = l.from_issue_id
		JOIN projects p ON p.id = i.project_id
		WHERE ` + predicate + `
	) ` + scheduledIssueSelect + ` WHERE i.id IN (SELECT id FROM descendants)
		AND NOT (i.id = ANY($1::bigint[])) ORDER BY i.uid`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("read UI descendant issues: %w", mapSQLError(err, nil))
	}
	issues := []db.UIIssue{}
	for rows.Next() {
		issue, recurrenceTimezone, err := scanScheduledIssue(ctx, rows)
		if err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		uiIssue := makeUIIssue(issue, projectNames[issue.ProjectID], nil)
		// The view's dates without its match: descendants ignore the filters.
		uiIssue.ScheduledOnDate, uiIssue.DeadlineOnDate, _, err = db.MatchUICalendarView(
			string(issue.Metadata), query,
			scheduleDefaultTimezone(recurrenceTimezone, query.DefaultTimezone),
		)
		if err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("read UI descendant %s calendar schedule: %w", issue.UID, err)
		}
		issues = append(issues, uiIssue)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, fmt.Errorf("iterate UI descendant issues: %w", mapSQLError(err, nil))
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("close UI descendant issues: %w", mapSQLError(err, nil))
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
	linkArgs := make([]any, 0, 2)
	childSet := uiPostgresIssueAllowlist(&linkArgs, "l.from_issue_id", childIDs)
	parentSet := uiPostgresIssueAllowlist(&linkArgs, "l.to_issue_id", slices.Concat(childIDs, seedIDs))
	linkRows, err := tx.QueryContext(ctx,
		uiLinkSelect+` WHERE l.type = 'parent' AND `+childSet+` AND `+parentSet+` ORDER BY l.id`, linkArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("read UI descendant links: %w", mapSQLError(err, nil))
	}
	links, err := collectUIDetailedLinks(linkRows)
	if err != nil {
		return nil, nil, err
	}
	db.RecordExposedUILinks(ctx, links)
	return issues, links, nil
}

// ReadUIReferenceHydration captures bounded issue summaries, their owning
// project IDs, and the event cursor in one repeatable-read transaction.
func (s *Store) ReadUIReferenceHydration(
	ctx context.Context,
	query db.UIReferencesQuery,
) (db.UIReferenceHydration, error) {
	tx, err := s.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return db.UIReferenceHydration{}, fmt.Errorf("begin UI reference hydration read: %w", mapSQLError(err, nil))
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
		return db.UIReferenceHydration{}, fmt.Errorf("commit UI reference hydration read: %w", mapSQLError(err, nil))
	}
	return capture, nil
}

// ReadUIReferences captures bounded typeahead choices and their cursor in one
// read-only repeatable-read transaction.
func (s *Store) ReadUIReferences(ctx context.Context, query db.UIReferencesQuery) (db.UIReferencesData, error) {
	tx, err := s.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return db.UIReferencesData{}, fmt.Errorf("begin UI references read: %w", mapSQLError(err, nil))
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
		inboxUID, err := db.EffectiveInboxProjectUID(ctx, tx, true)
		if err != nil {
			return db.UIReferencesData{}, mapSQLError(err, nil)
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
	if s.uiReadStage != nil {
		if err := s.uiReadStage(ctx); err != nil {
			return db.UIReferencesData{}, fmt.Errorf("UI read stage: %w", err)
		}
	}
	data.Issues, err = readUIReferenceIssues(ctx, tx, query, limit)
	if err != nil {
		return db.UIReferencesData{}, err
	}
	if query.Query == "" {
		ownerStatement := `
			SELECT i.owner, MIN(i.id)
			FROM issues i JOIN projects p ON p.id = i.project_id
			WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> $1
			  AND i.owner IS NOT NULL AND i.owner <> ''
		`
		ownerArgs := []any{db.SystemProjectName}
		ownerStatement, ownerArgs = appendUIReferenceIssueScopePostgres(ownerStatement, ownerArgs, query.AllowedIssueIDs)
		ownerStatement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &ownerArgs)
		ownerArgs = append(ownerArgs, limit)
		ownerStatement += fmt.Sprintf(` GROUP BY i.owner ORDER BY i.owner LIMIT $%d`, len(ownerArgs))
		data.Owners, err = readUIReferenceSuggestions(ctx, tx, ownerStatement, ownerArgs...)
		if err != nil {
			return db.UIReferencesData{}, err
		}
		labelStatement := `
			SELECT il.label, MIN(i.id)
			FROM issue_labels il
			JOIN issues i ON i.id = il.issue_id
			JOIN projects p ON p.id = i.project_id
			WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> $1
		`
		labelArgs := []any{db.SystemProjectName}
		labelStatement, labelArgs = appendUIReferenceIssueScopePostgres(labelStatement, labelArgs, query.AllowedIssueIDs)
		labelStatement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &labelArgs)
		labelArgs = append(labelArgs, limit)
		labelStatement += fmt.Sprintf(` GROUP BY il.label ORDER BY il.label LIMIT $%d`, len(labelArgs))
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
		return db.UIReferencesData{}, fmt.Errorf("commit UI references read: %w", mapSQLError(err, nil))
	}
	return data, nil
}

func appendUIReferenceIssueScopePostgres(statement string, args []any, issueIDs []int64) (string, []any) {
	if issueIDs == nil {
		return statement, args
	}
	if len(issueIDs) == 0 {
		return statement + ` AND FALSE`, args
	}
	args = append(args, issueIDs)
	return statement + fmt.Sprintf(` AND i.id = ANY($%d::bigint[])`, len(args)), args
}

type uiQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func maxUIEventID(ctx context.Context, queryer uiQueryer) (int64, error) {
	var cursor int64
	if err := queryer.QueryRowContext(ctx, db.UIEventCursorSQL).Scan(&cursor); err != nil {
		return 0, fmt.Errorf("read UI event cursor: %w", mapSQLError(err, nil))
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
	statement := projectSelect + ` WHERE deleted_at IS NULL AND name <> $1`
	// #nosec G202 -- Authorization predicates use fixed SQL identifiers and generated placeholders; all identities remain bound values.
	statement += " AND " + authorizedProjectPredicate(ctx, "uid", &args) + ` ORDER BY name ASC`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("read UI projects: %w", mapSQLError(err, nil))
	}
	projects := []db.UIProject{}
	projectNames := make(map[int64]string)
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		db.OverlayLocalInboxMetadata(&project, inboxUID)
		projectNames[project.ID] = project.Name
		projects = append(projects, db.UIProject{Project: project})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, fmt.Errorf("iterate UI projects: %w", mapSQLError(err, nil))
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("close UI projects: %w", mapSQLError(err, nil))
	}
	return projects, projectNames, nil
}

func readUIProjectNames(ctx context.Context, tx *sql.Tx) (map[int64]string, error) {
	args := []any{db.SystemProjectName}
	// #nosec G202 -- Authorization predicates use fixed SQL identifiers and generated placeholders; all identities remain bound values.
	statement := `SELECT id, name FROM projects WHERE deleted_at IS NULL AND name <> $1 AND ` + authorizedProjectPredicate(ctx, "uid", &args) + ` ORDER BY name`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI project names: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()
	projectNames := make(map[int64]string)
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, fmt.Errorf("scan UI project name: %w", mapSQLError(err, nil))
		}
		projectNames[id] = name
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate UI project names: %w", mapSQLError(err, nil))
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
		WHERE p.deleted_at IS NULL AND p.name <> $1 AND `+predicate+`
		GROUP BY p.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI project stats: %w", mapSQLError(err, nil))
	}
	statsByProject := make(map[int64]db.ProjectStats)
	for rows.Next() {
		var projectID int64
		var stats db.ProjectStats
		var lastEventAt sql.NullString
		if err := rows.Scan(&projectID, &stats.Open, &stats.Closed, &lastEventAt); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan UI project stats: %w", mapSQLError(err, nil))
		}
		if lastEventAt.Valid {
			parsed, err := parseStoredTime(lastEventAt.String)
			if err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("parse UI project last event: %w", err)
			}
			stats.LastEventAt = &parsed
		}
		statsByProject[projectID] = stats
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate UI project stats: %w", mapSQLError(err, nil))
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close UI project stats: %w", mapSQLError(err, nil))
	}
	return statsByProject, nil
}

func readUIIssues(ctx context.Context, tx *sql.Tx, query db.UISnapshotQuery,
	projectNames map[int64]string, inboxUID string,
) ([]db.UIIssue, *int, error) {
	statement := scheduledIssueSelect + ` LEFT JOIN issues_search s ON s.issue_id = i.id WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> $1`
	args := []any{db.SystemProjectName}
	statement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	if query.ProjectUID != "" {
		args = append(args, query.ProjectUID)
		statement += fmt.Sprintf(` AND p.uid = $%d`, len(args))
	}
	if query.AllowedIssueIDs != nil {
		if len(query.AllowedIssueIDs) == 0 {
			statement += ` AND FALSE`
		} else {
			args = append(args, query.AllowedIssueIDs)
			statement += fmt.Sprintf(` AND i.id = ANY($%d::bigint[])`, len(args))
		}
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
					AND COALESCE((i.metadata::jsonb ->> 'someday')::boolean, false) = false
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
			statusPredicates = append(statusPredicates, `i.status IN (`+uiPostgresArgs(&args, persistedStatuses)+`)`)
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
			statement += ` AND FALSE`
		} else {
			args = append(args, inboxUID)
			statement += fmt.Sprintf(` AND p.uid = $%d`, len(args))
		}
	case "today":
		statement += ` AND (i.metadata::jsonb ->> 'scheduled_on' IS NOT NULL` +
			` OR i.metadata::jsonb ->> 'deadline_on' IS NOT NULL)`
	case "upcoming":
		statement += ` AND i.metadata::jsonb ->> 'scheduled_on' IS NOT NULL`
	case "delegated":
		statement += ` AND jsonb_typeof(i.metadata::jsonb -> 'teammate') = 'string'`
	case "deadlines":
		statement += ` AND i.metadata::jsonb ->> 'deadline_on' IS NOT NULL`
	}
	owners := uiFilterValues(query.Owners, query.Owner)
	if len(owners) > 0 {
		statement += ` AND i.owner IN (` + uiPostgresArgs(&args, owners) + `)`
		if readyRequested {
			args = append(args, formatStoredTime(readyAt))
			statement += fmt.Sprintf(` AND (i.assignment_expires_on IS NULL OR i.assignment_expires_on > $%d)`, len(args))
		}
	}
	labels := uiFilterValues(query.Labels, query.Label)
	if len(labels) > 0 {
		lowerLabels := make([]string, len(labels))
		for i, label := range labels {
			lowerLabels[i] = strings.ToLower(label)
		}
		statement += ` AND EXISTS (SELECT 1 FROM issue_labels il WHERE il.issue_id = i.id AND il.label IN (` +
			uiPostgresArgs(&args, lowerLabels) + `))`
	}
	if words := db.FoldSearchWords(query.Text); len(words) > 0 {
		args = append(args, words, textmatch.Fold(query.Text))
		predicate := fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM unnest($%d::text[]) AS word
			WHERE strpos(s.title_fold, word) = 0
				AND strpos(s.body_fold, word) = 0
				AND strpos(LOWER(i.short_id), word) = 0
				AND NOT (strpos(word, '#' || LOWER(i.short_id)) > 0
					AND strpos(kata_fold(p.name) || '#' || LOWER(i.short_id), word) > 0)
				AND NOT (strpos($%d, kata_fold(p.name) || '#' || LOWER(i.short_id)) > 0
					AND strpos(' ' || kata_fold(p.name) || ' ', ' ' || word || ' ') > 0)
				AND NOT EXISTS (
					SELECT 1 FROM comments c
					WHERE c.issue_id = i.id AND strpos(c.body_fold, word) > 0
				)
		)`, len(args)-1, len(args))
		if len(query.TextMatchIDs) > 0 {
			args = append(args, query.TextMatchIDs)
			predicate += fmt.Sprintf(` OR i.id = ANY($%d::bigint[])`, len(args))
		}
		statement += ` AND (` + predicate + `)`
	}
	if len(query.Relationships) > 0 {
		predicates := uiPostgresRelationshipPredicates(ctx, query.Relationships, &args)
		statement += ` AND (` + strings.Join(predicates, " OR ") + `)`
	}
	limit := min(query.Limit, 1000)
	postFiltered := filterReadySchedules || filterCalendarSchedules || filterDelegated
	scan := func(statement string, args []any, limit int) ([]db.UIIssue, error) {
		rows, err := tx.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, fmt.Errorf("read UI issues: %w", mapSQLError(err, nil))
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
			return nil, fmt.Errorf("iterate UI issues: %w", mapSQLError(err, nil))
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close UI issues: %w", mapSQLError(err, nil))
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
			openArgs = append(openArgs, limit)
			openStatement += fmt.Sprintf(` LIMIT $%d`, len(openArgs)) // #nosec G202 -- only a generated placeholder number is interpolated.
		}
		var err error
		issues, err = scan(openStatement, openArgs, limit)
		if err != nil {
			return nil, nil, err
		}
		closedStatement := statement + ` AND i.status = 'closed'`
		closedArgs := append(slices.Clone(args), query.ClosedLimit)
		closedPage, err := scan(
			// Federation sync keeps a peer's timestamp text, so order by instant, not text.
			closedStatement+` ORDER BY `+instantKeySQL("i", "closed_at")+fmt.Sprintf(` DESC NULLS LAST, i.id DESC LIMIT $%d`, len(closedArgs)), // #nosec G202 -- only package-built SQL and a generated placeholder number are interpolated.
			closedArgs, query.ClosedLimit,
		)
		if err != nil {
			return nil, nil, err
		}
		issues = append(issues, closedPage...)
		var total int
		// #nosec G202 -- closedStatement holds only fixed SQL fragments and numbered placeholders; values stay bound.
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+closedStatement+`) closed_issues`, args...).Scan(&total); err != nil {
			return nil, nil, fmt.Errorf("count UI closed issues: %w", mapSQLError(err, nil))
		}
		closedTotal = &total
	} else {
		statement += ` ORDER BY i.updated_at DESC, i.id DESC`
		if limit > 0 && !postFiltered {
			args = append(args, limit)
			statement += fmt.Sprintf(` LIMIT $%d`, len(args)) // #nosec G202 -- only a generated placeholder number is interpolated.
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

func readUILabelsForIssues(ctx context.Context, tx *sql.Tx, issues []db.UIIssue) error {
	if len(issues) == 0 {
		return nil
	}
	indexByID := make(map[int64]int, len(issues))
	issueIDs := make([]int64, len(issues))
	for idx := range issues {
		issues[idx].Labels = []string{}
		issueIDs[idx] = issues[idx].ID
		indexByID[issues[idx].ID] = idx
	}
	rows, err := tx.QueryContext(ctx, `SELECT issue_id, label FROM issue_labels
		WHERE issue_id = ANY($1::bigint[]) ORDER BY issue_id, label`, issueIDs)
	if err != nil {
		return fmt.Errorf("read UI label batch: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var issueID int64
		var label string
		if err := rows.Scan(&issueID, &label); err != nil {
			return fmt.Errorf("scan UI label batch: %w", mapSQLError(err, nil))
		}
		idx, ok := indexByID[issueID]
		if ok {
			issues[idx].Labels = append(issues[idx].Labels, label)
		}
	}
	return mapSQLError(rows.Err(), nil)
}

// readUICommentCounts fills each collection issue's comment count.
func readUICommentCounts(ctx context.Context, tx *sql.Tx, issues []db.UIIssue) error {
	if len(issues) == 0 {
		return nil
	}
	indexByID := make(map[int64]int, len(issues))
	issueIDs := make([]int64, len(issues))
	for idx := range issues {
		issueIDs[idx] = issues[idx].ID
		indexByID[issues[idx].ID] = idx
	}
	rows, err := tx.QueryContext(ctx, `SELECT issue_id, COUNT(*) FROM comments
		WHERE issue_id = ANY($1::bigint[]) GROUP BY issue_id`, issueIDs)
	if err != nil {
		return fmt.Errorf("read UI comment counts: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var issueID, count int64
		if err := rows.Scan(&issueID, &count); err != nil {
			return fmt.Errorf("scan UI comment counts: %w", mapSQLError(err, nil))
		}
		if idx, ok := indexByID[issueID]; ok {
			issues[idx].CommentCount = count
		}
	}
	return mapSQLError(rows.Err(), nil)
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

// uiPostgresRelationshipPredicates renders each requested relationship filter
// as an EXISTS over the `relation` links alias. Every predicate carries the
// caller's endpoint authorization, appending its bindings to args.
func uiPostgresRelationshipPredicates(ctx context.Context, relationships []string, args *[]any) []string {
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

func uiPostgresArgs(args *[]any, values []string) string {
	placeholders := make([]string, 0, len(values))
	for _, value := range values {
		*args = append(*args, value)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(*args)))
	}
	return strings.Join(placeholders, ",")
}

func readUIIssueByUID(ctx context.Context, tx *sql.Tx, issueUID string,
	projectNames map[int64]string, allowedIssueIDs []int64,
) (db.UIIssue, string, error) {
	statement := scheduledIssueSelect + ` WHERE i.uid = $1 AND i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> $2`
	statement, args := appendUIReferenceIssueScopePostgres(statement, []any{issueUID, db.SystemProjectName}, allowedIssueIDs)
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
	var archived bool
	err := tx.QueryRowContext(ctx, `
		SELECT i.deleted_at IS NOT NULL OR p.deleted_at IS NOT NULL
		FROM issues i JOIN projects p ON p.id = i.project_id
		WHERE i.uid = $1 AND `+predicate, args...).Scan(&archived)
	if errors.Is(err, sql.ErrNoRows) {
		return "missing", nil
	}
	if err != nil {
		return "", fmt.Errorf("read selected UI state: %w", mapSQLError(err, nil))
	}
	if archived {
		return "archived", nil
	}
	return "missing", nil
}

func makeUIIssue(issue db.Issue, projectName string, labels []string) db.UIIssue {
	if labels == nil {
		labels = []string{}
	}
	return db.UIIssue{Issue: issue, ProjectName: projectName,
		QualifiedID: projectName + "#" + issue.ShortID, Labels: labels}
}

func readUILabelStrings(ctx context.Context, tx *sql.Tx, issueID int64) ([]string, error) {
	return readUIReferenceStrings(ctx, tx,
		`SELECT label FROM issue_labels WHERE issue_id = $1 ORDER BY label`, issueID)
}

func readUIIssueLabels(ctx context.Context, tx *sql.Tx, issueID int64) ([]db.IssueLabel, error) {
	rows, err := tx.QueryContext(ctx, labelSelect+` WHERE issue_id = $1 ORDER BY label`, issueID)
	if err != nil {
		return nil, fmt.Errorf("read selected UI labels: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()
	labels := []db.IssueLabel{}
	for rows.Next() {
		label, err := scanLabel(rows)
		if err != nil {
			return nil, err
		}
		labels = append(labels, label)
	}
	return labels, mapSQLError(rows.Err(), nil)
}

func readUILinksForIssue(ctx context.Context, tx *sql.Tx, issueID int64, allowedIssueIDs []int64) ([]db.UILink, error) {
	args := []any{issueID}
	// Read the issue's links before joining. Until PostgreSQL has gathered
	// statistics it expects few live issues, and joins every pair of them
	// before it looks at a link.
	statement := `WITH links AS MATERIALIZED (` + linkSelect + ` WHERE from_issue_id = $1 OR to_issue_id = $1)
		` + uiLinkSelect + `
		WHERE fi.deleted_at IS NULL AND fp.deleted_at IS NULL
		AND ti.deleted_at IS NULL AND tp.deleted_at IS NULL`
	if allow := uiPostgresIssueAllowlist(&args, `l.from_issue_id`, allowedIssueIDs); allow != "" {
		statement += ` AND ` + allow
	}
	if allow := uiPostgresIssueAllowlist(&args, `l.to_issue_id`, allowedIssueIDs); allow != "" {
		statement += ` AND ` + allow // #nosec G202 -- the predicate contains only a fixed column name and a generated $N placeholder; values stay bound.
	}
	// #nosec G202 -- Authorization predicates use fixed SQL identifiers and generated placeholders; all identities remain bound values.
	statement += " AND " + authorizedLinkPredicate(ctx, "l.", &args)
	statement += ` ORDER BY l.id`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read selected UI links: %w", mapSQLError(err, nil))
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
	rows, err := tx.QueryContext(ctx,
		`SELECT id, title FROM issues WHERE id = ANY($1::bigint[])`, db.UILinkEndpointIDs(links))
	if err != nil {
		return fmt.Errorf("read UI link titles: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()
	titles := map[int64]string{}
	for rows.Next() {
		var id int64
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			return fmt.Errorf("scan UI link title: %w", mapSQLError(err, nil))
		}
		titles[id] = title
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read UI link titles: %w", mapSQLError(err, nil))
	}
	db.SetUILinkTitles(links, titles)
	return nil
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
		return nil, mapSQLError(err, nil)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close UI links: %w", mapSQLError(err, nil))
	}
	return links, nil
}

func readUIRecurrences(ctx context.Context, tx *sql.Tx, projectUID string) ([]db.Recurrence, error) {
	statement := recurrenceListSelect + ` JOIN projects p ON p.id = r.project_id
		WHERE r.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> $1`
	args := []any{db.SystemProjectName}
	statement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	if projectUID != "" {
		args = append(args, projectUID)
		statement += fmt.Sprintf(` AND p.uid = $%d`, len(args)) // #nosec G202 -- only a generated placeholder number is interpolated.
	}
	statement += ` ORDER BY r.created_at DESC, r.id DESC`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI recurrences: %w", mapSQLError(err, nil))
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
	return recurrences, mapSQLError(rows.Err(), nil)
}

func readUIHistory(ctx context.Context, tx *sql.Tx, issueUID string) ([]db.Event, error) {
	args := []any{issueUID}
	// #nosec G202 -- Authorization predicates use fixed SQL identifiers and generated placeholders; all identities remain bound values.
	statement := eventSelect + ` WHERE (e.issue_uid = $1 OR e.related_issue_uid = $1) AND ` + authorizedEventPredicate(ctx, &args) + ` ORDER BY e.id DESC LIMIT 500`
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI history: %w", mapSQLError(err, nil))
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
		return nil, mapSQLError(err, nil)
	}
	if err := rows.Close(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	filtered := make([]db.Event, 0, len(history))
	lookup := eventIssueLookup(ctx, tx)
	for _, event := range history {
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

func readUIGraphLinks(ctx context.Context, tx *sql.Tx, issues []db.UIIssue) ([]db.UILink, error) {
	if len(issues) == 0 {
		return []db.UILink{}, nil
	}
	ids := make([]int64, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	args := make([]any, 0, 2)
	fromSet := uiPostgresIssueAllowlist(&args, "l.from_issue_id", ids)
	toSet := uiPostgresIssueAllowlist(&args, "l.to_issue_id", ids)
	rows, err := tx.QueryContext(ctx, uiLinkSelect+` WHERE `+fromSet+` AND `+toSet+` ORDER BY l.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI graph links: %w", mapSQLError(err, nil))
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
	args := make([]any, 0, 2)
	fromSet := uiPostgresIssueAllowlist(&args, "from_issue_id", ids)
	toSet := uiPostgresIssueAllowlist(&args, "to_issue_id", ids)
	rows, err := tx.QueryContext(ctx, linkSelect+` WHERE `+fromSet+` OR `+toSet+` ORDER BY id`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("read unresolved UI graph links: %w", mapSQLError(err, nil))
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
	args := make([]any, 0, 1)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM issues WHERE `+uiPostgresIssueAllowlist(&args, "id", issueIDs), args...) // #nosec G202 -- the predicate contains only a fixed column name and a generated placeholder; values stay bound.
	if err != nil {
		return nil, fmt.Errorf("check unresolved UI graph endpoints: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan unresolved UI graph endpoint: %w", mapSQLError(err, nil))
		}
		existing[id] = struct{}{}
	}
	return existing, mapSQLError(rows.Err(), nil)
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
	args := make([]any, 0, 2)
	fromSet := uiPostgresIssueAllowlist(&args, "l.from_issue_id", ids)
	toSet := uiPostgresIssueAllowlist(&args, "l.to_issue_id", ids)
	statement := uiLinkSelect + ` WHERE (` + fromSet + ` OR ` + toSet + `)
		AND fi.deleted_at IS NULL AND fp.deleted_at IS NULL
		AND ti.deleted_at IS NULL AND tp.deleted_at IS NULL` // #nosec G202 -- endpoint predicates use fixed column names and bound issue ID sets.
	if allow := uiPostgresIssueAllowlist(&args, `l.from_issue_id`, allowedIssueIDs); allow != "" {
		statement += ` AND ` + allow
	}
	if allow := uiPostgresIssueAllowlist(&args, `l.to_issue_id`, allowedIssueIDs); allow != "" {
		statement += ` AND ` + allow
	}
	statement += " AND " + authorizedLinkPredicate(ctx, "l.", &args)
	statement += ` ORDER BY l.id`
	if onDetailRead != nil {
		onDetailRead()
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI collection links: %w", mapSQLError(err, nil))
	}
	links, err := collectUIDetailedLinks(rows)
	if err != nil {
		return nil, err
	}
	db.RecordExposedUILinks(ctx, links)
	return links, nil
}

// uiPostgresIssueAllowlist renders the scoped authorization candidate set as
// a column predicate. nil means the caller is unrestricted (no predicate); a
// non-nil slice restricts the column to its members, failing closed when
// empty.
func uiPostgresIssueAllowlist(args *[]any, column string, issueIDs []int64) string {
	if issueIDs == nil {
		return ""
	}
	if len(issueIDs) == 0 {
		return "FALSE"
	}
	*args = append(*args, issueIDs)
	// #nosec G202 -- only a generated placeholder number is interpolated.
	return fmt.Sprintf(`%s = ANY($%d::bigint[])`, column, len(*args))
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
		var createdAt string
		if err := rows.Scan(
			&link.ID, &link.FromIssueID, &link.FromIssueUID,
			&link.ToIssueID, &link.ToIssueUID, &link.Type, &link.Author, &createdAt,
			&fromProject, &fromShort, &link.FromStatus, &toProject, &toShort, &link.ToStatus,
		); err != nil {
			return nil, fmt.Errorf("scan detailed UI link: %w", mapSQLError(err, nil))
		}
		var err error
		link.CreatedAt, err = parseStoredTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse detailed UI link created_at: %w", err)
		}
		link.FromQualifiedID = fromProject + "#" + fromShort
		link.ToQualifiedID = toProject + "#" + toShort
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, mapSQLError(err, nil)
	}
	return links, mapSQLError(rows.Close(), nil)
}

func readUIReferenceScope(
	ctx context.Context, tx *sql.Tx, issueUIDs []string,
) ([]string, []int64, error) {
	if len(issueUIDs) == 0 {
		return []string{}, []int64{}, nil
	}
	args := []any{db.SystemProjectName}
	predicate := authorizedProjectPredicate(ctx, "p.uid", &args)
	placeholders := make([]string, 0, len(issueUIDs))
	for _, issueUID := range issueUIDs {
		args = append(args, issueUID)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
	}
	statement := `SELECT i.uid, i.project_id
		FROM issues i JOIN projects p ON p.id = i.project_id
		WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> $1
		AND i.uid IN (` + strings.Join(placeholders, ",") + `) AND ` + predicate + `
		ORDER BY i.uid` // #nosec G202 -- only SQL placeholders are constructed.
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("read UI reference scope: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()
	resolvedUIDs := []string{}
	projectIDs := []int64{}
	for rows.Next() {
		var issueUID string
		var projectID int64
		if err := rows.Scan(&issueUID, &projectID); err != nil {
			return nil, nil, fmt.Errorf("scan UI reference scope: %w", mapSQLError(err, nil))
		}
		resolvedUIDs = append(resolvedUIDs, issueUID)
		if !slices.Contains(projectIDs, projectID) {
			projectIDs = append(projectIDs, projectID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate UI reference scope: %w", mapSQLError(err, nil))
	}
	slices.Sort(projectIDs)
	return resolvedUIDs, projectIDs, nil
}

func readUIReferenceIssues(ctx context.Context, tx *sql.Tx, query db.UIReferencesQuery,
	limit int,
) ([]db.UIIssueReference, error) {
	statement := `SELECT i.id, i.project_id, i.uid, p.uid, p.name, i.short_id, i.title, i.status
		FROM issues i JOIN projects p ON p.id = i.project_id LEFT JOIN issues_search s ON s.issue_id = i.id
		WHERE i.deleted_at IS NULL AND p.deleted_at IS NULL AND p.name <> $1`
	args := []any{db.SystemProjectName}
	statement += " AND " + authorizedProjectPredicate(ctx, "p.uid", &args)
	if query.ProjectUID != "" {
		args = append(args, query.ProjectUID)
		statement += fmt.Sprintf(` AND p.uid = $%d`, len(args))
	}
	if query.Status != "" {
		args = append(args, query.Status)
		statement += fmt.Sprintf(` AND i.status = $%d`, len(args))
	}
	if query.AllowedIssueIDs != nil {
		if len(query.AllowedIssueIDs) == 0 {
			statement += ` AND FALSE`
		} else {
			args = append(args, query.AllowedIssueIDs)
			statement += fmt.Sprintf(` AND i.id = ANY($%d::bigint[])`, len(args))
		}
	}
	if len(query.IssueUIDs) > 0 {
		placeholders := make([]string, 0, len(query.IssueUIDs))
		for _, issueUID := range query.IssueUIDs {
			args = append(args, issueUID)
			placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
		}
		statement += ` AND i.uid IN (` + strings.Join(placeholders, ",") + `)` // #nosec G202 -- only SQL placeholders are constructed.
	}
	words, phrase := db.FoldSearchWords(query.Query), textmatch.Fold(query.Query)
	if len(words) > 0 {
		args = append(args, words, phrase)
		statement += fmt.Sprintf(` AND (NOT EXISTS (
			SELECT 1 FROM unnest($%d::text[]) AS word
			WHERE strpos(COALESCE(s.title_fold, ''), word) = 0
		) OR strpos(kata_fold(p.name) || '#' || LOWER(i.short_id), $%d) > 0)`, len(args)-1, len(args))
	}
	statement += " ORDER BY "
	if len(words) > 0 && phrase != words[0] {
		args = append(args, strings.Join(strings.Fields(phrase), " "))
		statement += fmt.Sprintf(`(strpos(COALESCE(s.title_fold, ''), $%[1]d) > 0 OR strpos(COALESCE(s.title_fold, ''), $%[2]d) > 0
			OR strpos(kata_fold(p.name) || '#' || LOWER(i.short_id), $%[2]d) > 0) DESC, `, len(args), len(args)-1)
	}
	args = append(args, limit)
	statement += fmt.Sprintf(`p.name, i.short_id LIMIT $%d`, len(args)) // #nosec G202 -- only a generated placeholder number is interpolated.
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI issue references: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()
	issues := []db.UIIssueReference{}
	for rows.Next() {
		var issue db.UIIssueReference
		var issueID, projectID int64
		if err := rows.Scan(&issueID, &projectID, &issue.UID, &issue.ProjectUID, &issue.ProjectName,
			&issue.ShortID, &issue.Title, &issue.Status); err != nil {
			return nil, fmt.Errorf("scan UI issue reference: %w", mapSQLError(err, nil))
		}
		issue.QualifiedID = issue.ProjectName + "#" + issue.ShortID
		db.RecordExposedIssue(ctx, issueID)
		issues = append(issues, issue)
	}
	return issues, mapSQLError(rows.Err(), nil)
}

// readUIReferenceSuggestions reads aggregate owner or label choices. Each row
// carries one representative contributing issue, MIN(i.id), which is recorded
// for the project access release. Recording every contributor would be
// unbounded; one per choice is bounded by the limit and fails closed: if the
// representative moves out of the caller's projects mid-request the response
// is withheld, even when another visible issue still contributes the choice.
// That rare over-withholding is the accepted cost.
func readUIReferenceSuggestions(ctx context.Context, tx *sql.Tx, statement string,
	args ...any,
) ([]string, error) {
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI reference choices: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()
	values := []string{}
	for rows.Next() {
		var value string
		var representativeID int64
		if err := rows.Scan(&value, &representativeID); err != nil {
			return nil, fmt.Errorf("scan UI reference choice: %w", mapSQLError(err, nil))
		}
		db.RecordExposedIssue(ctx, representativeID)
		values = append(values, value)
	}
	return values, mapSQLError(rows.Err(), nil)
}

func readUIReferenceStrings(ctx context.Context, tx *sql.Tx, statement string,
	args ...any,
) ([]string, error) {
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read UI reference choices: %w", mapSQLError(err, nil))
	}
	defer func() { _ = rows.Close() }()
	values := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, fmt.Errorf("scan UI reference choice: %w", mapSQLError(err, nil))
		}
		values = append(values, value)
	}
	return values, mapSQLError(rows.Err(), nil)
}
