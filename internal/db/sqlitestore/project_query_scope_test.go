package sqlitestore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func seedAuthorizedRelationships(t testing.TB, projectCount, issueCount, childCount int) (*Store, []string, []int64) {
	t.Helper()
	store := openUIStore(t)
	projects := make([]string, projectCount)
	for i := range projects {
		projects[i] = createUIProject(t, store, fmt.Sprintf("project-%02d", i+1)).UID
	}
	_, err := store.ExecContext(t.Context(), `WITH RECURSIVE sequence(n) AS (
		VALUES(1) UNION ALL SELECT n+1 FROM sequence WHERE n<?
	)
	INSERT INTO issues (id, uid, project_id, short_id, title, author)
	SELECT n, printf('%026d', n),
	       (SELECT id FROM projects WHERE name=printf('project-%02d', (n-1)%?+1)),
	       printf('%06d', n), 'Issue ' || n, 'user-a'
	FROM sequence`, issueCount, projectCount)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `INSERT INTO links
		(from_issue_id, to_issue_id, from_issue_uid, to_issue_uid, type, author)
		SELECT child.id, parent.id, child.uid, parent.uid, 'parent', 'user-a'
		FROM issues child JOIN issues parent ON parent.id=1
		WHERE child.id BETWEEN 2 AND ?`, childCount+1)
	require.NoError(t, err)
	ids := make([]int64, childCount)
	for i := range ids {
		ids[i] = int64(i + 2)
	}
	return store, projects, ids
}

// Authorized relationship queries must check link endpoints by primary key
// rather than materializing or scanning all authorized issues.
func TestRelationshipsByIssuesAuthorizedPlanAndBudget(t *testing.T) {
	t.Parallel()
	const childCount = 50
	store, projects, ids := seedAuthorizedRelationships(t, 10, 1_500, childCount)
	raw, err := sql.Open("sqlite", store.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	raw.SetMaxOpenConns(1)
	reader := &Store{DB: raw}
	authCtx := db.WithAuthorizedProjects(t.Context(), projects)

	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := raw.ExecContext(t.Context(), "ANALYZE")
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			placeholders, args := relationshipChunkPlaceholders(ids)
			endpoints := authorizedLinkPredicate(authCtx, "l.", &args)
			query := `SELECT l.from_issue_id, parent.id
				FROM links l
				JOIN issues child ON child.id = l.from_issue_id
				JOIN issues parent ON parent.id = l.to_issue_id
				WHERE l.type = 'parent'
				  AND l.from_issue_id IN (` + placeholders + `)
				  AND ` + endpoints + `
				ORDER BY l.from_issue_id ASC`
			rows, err := raw.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
			require.NoError(t, err)
			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
				details = append(details, detail)
			}
			require.NoError(t, rows.Err())
			require.NoError(t, rows.Close())
			plan := strings.Join(details, "\n")
			t.Logf("plan:\n%s", plan)
			require.Equal(t, 2, strings.Count(plan, "SEARCH endpoint EXISTS USING INTEGER PRIMARY KEY"), "both link endpoints must seek issues by primary key")
			require.NotContains(t, plan, "SCAN endpoint")

			conn, err := raw.Conn(t.Context())
			require.NoError(t, err)
			cronPullPageFetches(t, conn, true)
			require.NoError(t, conn.Close())
			got, err := reader.RelationshipsByIssues(authCtx, ids)
			require.NoError(t, err)
			conn, err = raw.Conn(t.Context())
			require.NoError(t, err)
			pages := cronPullPageFetches(t, conn, false)
			require.NoError(t, conn.Close())

			require.Len(t, got, childCount)
			for _, id := range ids {
				require.NotNil(t, got[id].ParentIssueID, "child %d", id)
				require.Equal(t, int64(1), *got[id].ParentIssueID, "child %d", id)
			}
			t.Logf("1.5k issues / 50 children: %d page fetches", pages)
			require.LessOrEqual(t, pages, 150, "authorized relationship hydration must not scan all issues")
		})
	}
}

func BenchmarkRelationshipsByIssuesAuthorized(b *testing.B) {
	store, projects, ids := seedAuthorizedRelationships(b, 34, 61_202, 281)
	authCtx := db.WithAuthorizedProjects(b.Context(), projects)
	b.ReportAllocs()
	for b.Loop() {
		got, err := store.RelationshipsByIssues(authCtx, ids)
		require.NoError(b, err)
		require.Len(b, got, len(ids))
	}
}

// A link is visible only when both of its endpoints are in an authorized
// project, whichever alias the query gives the links table.
func TestAuthorizedLinkPredicateBoundsBothEndpoints(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := openUIStore(t)
	visible := createUIProject(t, store, "spoke-project")
	hidden := createUIProject(t, store, "hub-project")
	create := func(projectID int64, title string) db.Issue {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: projectID, Title: title, Author: "user-a"})
		require.NoError(t, err)
		return issue
	}
	a, b, h := create(visible.ID, "a"), create(visible.ID, "b"), create(hidden.ID, "h")
	for _, link := range []db.CreateLinkParams{
		{FromIssueID: a.ID, ToIssueID: b.ID, Type: "related", Author: "user-a"},
		{FromIssueID: a.ID, ToIssueID: h.ID, Type: "blocks", Author: "user-a"},
		{FromIssueID: h.ID, ToIssueID: b.ID, Type: "blocks", Author: "user-a"},
	} {
		_, err := store.CreateLink(ctx, link)
		require.NoError(t, err)
	}
	count := func(ctx context.Context, from, prefix string) int {
		var args []any
		var n int
		require.NoError(t, store.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+from+` WHERE `+authorizedLinkPredicate(ctx, prefix, &args), args...).Scan(&n))
		return n
	}
	for _, shape := range []struct{ from, prefix string }{{"links l", "l."}, {"links relation", "relation."}, {"links", ""}} {
		require.Equal(t, 3, count(ctx, shape.from, shape.prefix), "unrestricted %q", shape.prefix)
		require.Equal(t, 1, count(db.WithAuthorizedProjects(ctx, []string{visible.UID}), shape.from, shape.prefix), "visible only %q", shape.prefix)
		require.Equal(t, 0, count(db.WithAuthorizedProjects(ctx, []string{hidden.UID}), shape.from, shape.prefix), "hidden only %q", shape.prefix)
		require.Equal(t, 0, count(db.WithAuthorizedProjects(ctx, []string{}), shape.from, shape.prefix), "no projects %q", shape.prefix)
		require.Equal(t, 3, count(db.WithAuthorizedProjects(ctx, []string{visible.UID, hidden.UID}), shape.from, shape.prefix), "both %q", shape.prefix)
	}
}
