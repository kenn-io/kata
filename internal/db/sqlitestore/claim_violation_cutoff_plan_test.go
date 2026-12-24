package sqlitestore

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/uid"
)

type capturedCutoffQuery struct {
	store *Store
	query string
	args  []any
}

func (q *capturedCutoffQuery) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	q.query = query
	q.args = append([]any(nil), args...)
	return q.store.QueryRowContext(ctx, query, args...)
}

// kata show reads the claim cutoff for every issue. Without planner
// statistics, SQLite must still seek the issue's own events instead of
// walking every event in the project.
func TestClaimViolationCutoffSeeksIssueEvents(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)

	capture := &capturedCutoffQuery{store: store}
	cutoff, err := claimViolationCutoffForIssue(ctx, capture, project.ID, "01ARZ3NDEKTSV4RRFFQ69AAA11")
	require.NoError(t, err)
	require.Equal(t, int64(9223372036854775807), cutoff, "an issue with no claim history has no cutoff")

	joined := explainQueryPlan(t, store, capture.query, capture.args...)
	require.NotContains(t, joined, "idx_events_project", "cutoff must not walk the project's events: %s", joined)
	require.Equal(t, 2, strings.Count(joined, "USING INDEX idx_events_issue_uid"), "both cutoff subqueries must seek the issue's events: %s", joined)

	countCapture := &capturedCutoffQuery{store: store}
	count, err := countUnresolvedClaimViolationsForIssue(ctx, countCapture, project.ID, "01ARZ3NDEKTSV4RRFFQ69AAA11", 1)
	require.NoError(t, err)
	require.Zero(t, count)
	joined = explainQueryPlan(t, store, countCapture.query, countCapture.args...)
	require.NotContains(t, joined, "idx_events_project", "violation count must not walk the project's events: %s", joined)
	require.Contains(t, joined, "USING INDEX idx_events_issue_uid", "violation count must seek the issue's events: %s", joined)
}

// Once an issue has a claim history the cutoff is a real event id, and the
// violation list must still seek the issue's events after it rather than every
// project event after it.
func TestIssueClaimViolationsListSeeksIssueEvents(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)

	joined := explainQueryPlan(t, store, issueClaimViolationsQuery, project.ID, "01ARZ3NDEKTSV4RRFFQ69AAA11", int64(1), 5)
	require.NotContains(t, joined, "idx_events_project", "violation list must not walk the project's events: %s", joined)
	require.Contains(t, joined, "SEARCH e USING INDEX idx_events_issue_uid", "violation list must seek the issue's events: %s", joined)
}

// Federation status must seek only claim violations, even without statistics.
func TestProjectClaimViolationsCountSeeksViolations(t *testing.T) {
	store, err := Open(t.Context(), filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(t.Context(), "example-project")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(t.Context(), db.CreateIssueParams{ProjectID: project.ID, Title: "Issue", Author: "worker"})
	require.NoError(t, err)
	for _, eventType := range []string{"claim.acquired", "claim.violated", "claim.released", "claim.violated"} {
		id, err := uid.New()
		require.NoError(t, err)
		_, err = store.ExecContext(t.Context(), `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash) VALUES(?,?,?,?,?,?,?,'worker','{}',1,0,?)`, id, store.InstanceUID(), project.ID, project.Name, issue.ID, issue.UID, eventType, strings.Repeat("c", 64))
		require.NoError(t, err)
	}
	capture := &capturedCutoffQuery{store: store}
	count, err := countUnresolvedClaimViolationsForProject(t.Context(), capture, project.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	for _, plan := range []string{
		explainQueryPlan(t, store, capture.query, capture.args...),
		explainQueryPlan(t, store, projectClaimViolationsQuery, project.ID, 5),
	} {
		require.Contains(t, plan, "SEARCH e USING INDEX idx_events_claim_violated", plan)
		require.NotContains(t, plan, "idx_events_project", plan)
		require.Equal(t, 2, strings.Count(plan, "USING INDEX idx_events_issue_uid"), plan)
	}
}

func explainQueryPlan(t *testing.T, store *Store, query string, args ...any) string {
	t.Helper()
	rows, err := store.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	return strings.Join(plan, "\n")
}
