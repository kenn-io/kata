package dbtest

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kit/growthtest"
)

// RunQuietFederationPollGrowth checks that repeating an empty federation poll
// of a quiet hub project costs the same whatever the project's size: while an
// unrelated project keeps writing past the poll's cursor, after the hub wrote
// long past it, and while nothing on the hub writes at all. Polls follow the cursor
// the hub returns, as a spoke does. The caller chooses the cost measure and its
// minimum meaningful value.
func RunQuietFederationPollGrowth(t *testing.T, open func(*testing.T) db.Storage, postgres bool, measure growthtest.Measure, floor float64) {
	t.Helper()
	for _, hubCase := range []struct {
		name         string
		small, large int
		maxRatio     float64
		behind       int
		hubWrites    bool
	}{
		{name: "busy hub", small: 100, large: 1000, maxRatio: 2, hubWrites: true},
		// Ten times the issues, where a per-issue cost per poll would show.
		{name: "busy hub large project", small: 1000, large: 10000, maxRatio: 1.5, hubWrites: true},
		{name: "busy hub long after the cursor", small: 100, large: 1000, maxRatio: 2, behind: 3000, hubWrites: true},
		{name: "idle hub after writes past the cursor", small: 100, large: 1000, maxRatio: 2, behind: 500},
		{name: "idle hub", small: 100, large: 1000, maxRatio: 2},
	} {
		t.Run(hubCase.name, func(t *testing.T) {
			growthtest.Run(t, growthtest.Check{
				Small: hubCase.small, Large: hubCase.large,
				MaxRatio: hubCase.maxRatio, Floor: floor,
				Measure: measure,
				Build: func(_ testing.TB, size int) (run, reset func()) {
					hub := newQuietPollHub(t, open(t), postgres, size)
					hub.unrelatedEvents(hubCase.behind)
					reset = func() {}
					if hubCase.hubWrites {
						reset = hub.unrelatedComment
					}
					return func() { require.Empty(t, hub.poll().Events) }, reset
				},
			})
		})
	}
}

// RunResumedFederationPollGrowth checks that an empty poll resuming after a
// long gap of unrelated hub writes costs the same whatever the gap's length.
func RunResumedFederationPollGrowth(t *testing.T, open func(*testing.T) db.Storage, postgres bool, measure growthtest.Measure, floor float64) {
	t.Helper()
	growthtest.Run(t, growthtest.Check{
		Small: 2000, Large: 20000,
		MaxRatio: 2, Floor: floor,
		Measure: measure,
		Build: func(_ testing.TB, size int) (run, reset func()) {
			hub := newQuietPollHub(t, open(t), postgres, 100)
			// The project is caught up past an unrelated write before the gap
			// opens.
			hub.unrelatedComment()
			require.Empty(t, hub.poll().Events)
			return func() { require.Empty(t, hub.poll().Events) }, func() { hub.unrelatedEvents(size) }
		},
	})
}

type quietPollHub struct {
	t         *testing.T
	store     db.Storage
	postgres  bool
	quiet     db.Project
	busy      db.Project
	busyIssue db.Issue
	cursor    int64
	inserted  int
}

// newQuietPollHub seeds a quiet federated project with issues issues and a
// busy one, and catches a poll cursor up to the quiet project's feed.
func newQuietPollHub(t *testing.T, store db.Storage, postgres bool, issues int) *quietPollHub {
	t.Helper()
	ctx := t.Context()
	hub := &quietPollHub{t: t, store: store, postgres: postgres}
	var err error
	hub.quiet, err = store.CreateProject(ctx, "quiet-project")
	require.NoError(t, err)
	hub.busy, err = store.CreateProject(ctx, "busy-project")
	require.NoError(t, err)
	for _, p := range []db.Project{hub.quiet, hub.busy} {
		_, err = store.EnableProjectFederation(ctx, p.ID, "tester")
		require.NoError(t, err)
	}
	hub.busyIssue, _, err = store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hub.busy.ID, Title: "Busy", Author: "tester"})
	require.NoError(t, err)
	seedQuietIssues(t, store, postgres, hub.quiet, issues)
	hub.catchUp(issues)
	return hub
}

func (h *quietPollHub) catchUp(minEvents int) {
	h.t.Helper()
	total := 0
	for {
		n := len(h.poll().Events)
		if n == 0 {
			break
		}
		total += n
	}
	require.GreaterOrEqual(h.t, total, minEvents)
}

// poll reads one page and moves the cursor where the hub says, as a spoke
// does.
func (h *quietPollHub) poll() db.FederationReadResult {
	h.t.Helper()
	out, err := h.store.ReadFederation(h.t.Context(), db.FederationReadParams{ProjectID: h.quiet.ID, Features: feddb.SupportedEventFeatures, AfterID: h.cursor, Limit: 1000})
	require.NoError(h.t, err)
	h.cursor = out.NextAfterID
	return out
}

func (h *quietPollHub) unrelatedComment() {
	h.t.Helper()
	_, _, err := h.store.CreateComment(h.t.Context(), db.CreateCommentParams{IssueID: h.busyIssue.ID, Body: "busy", Author: "tester"})
	require.NoError(h.t, err)
}

// unrelatedEvents appends n busy-project events.
func (h *quietPollHub) unrelatedEvents(n int) {
	h.t.Helper()
	AppendUnrelatedEvents(h.t, h.store, h.postgres, h.busy, h.busyIssue, h.inserted, n)
	h.inserted += n
}

// seedQuietIssues bulk-inserts n open issues and their matching issue.created
// events in project so setup does not spend tens of seconds running thousands
// of individual CreateIssue transactions.
func seedQuietIssues(t *testing.T, store db.Storage, postgres bool, project db.Project, n int) {
	t.Helper()
	if n <= 0 {
		return
	}
	ctx := t.Context()
	if postgres {
		execer, ok := store.(interface {
			ExecContext(context.Context, string, ...any) (sql.Result, error)
		})
		require.True(t, ok, "backend must expose its database handle")
		_, err := execer.ExecContext(ctx, `
WITH seeded AS (
	INSERT INTO issues(uid, project_id, short_id, title, author)
	SELECT '01M7'||lpad(x::text, 22, '0'), $1, lpad(x::text, 6, '0'), 'Quiet', 'tester'
	FROM generate_series(1, $2::int) AS n(x)
	RETURNING id, uid
)
INSERT INTO events(uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
SELECT '01M8'||lpad(row_number() OVER (ORDER BY id)::text, 22, '0'), $3, $1, $4, id, uid, 'issue.created', 'tester', '{"title":"Quiet"}', row_number() OVER (ORDER BY id), 0, repeat('a', 64)
FROM seeded
ORDER BY id`, project.ID, n, store.InstanceUID(), project.Name)
		require.NoError(t, err)
		return
	}
	beginner, ok := store.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	})
	require.True(t, ok, "backend must expose its database handle")
	tx, err := beginner.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
WITH RECURSIVE seq(x) AS (
	VALUES(1) UNION ALL SELECT x + 1 FROM seq WHERE x < ?
)
INSERT INTO issues(uid, project_id, short_id, title, author)
SELECT printf('01M7%022d', x), ?, printf('%06d', x), 'Quiet', 'tester' FROM seq`, n, project.ID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `
INSERT INTO events(uid, origin_instance_uid, project_id, project_name, issue_id, issue_uid, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
SELECT printf('01M8%022d', row_number() OVER (ORDER BY id)), ?, project_id, ?, id, uid, 'issue.created', 'tester', '{"title":"Quiet"}', row_number() OVER (ORDER BY id), 0, ?
FROM issues WHERE project_id = ? ORDER BY id`, store.InstanceUID(), project.Name, strings.Repeat("a", 64), project.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
}

// AppendUnrelatedEvents appends n events about issue, stamped to project, in
// one set-based SQL statement; creating thousands through the store API or
// row-by-row round trips would dominate a test's run time. Event UIDs continue
// from first, so each caller keeps its own count.
func AppendUnrelatedEvents(t *testing.T, store db.Storage, postgres bool, project db.Project, issue db.Issue, first, n int) {
	t.Helper()
	if n <= 0 {
		return
	}
	ctx := t.Context()
	execer, ok := store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	})
	require.True(t, ok, "backend must expose its database handle")
	if postgres {
		_, err := execer.ExecContext(ctx, `
INSERT INTO events(uid, origin_instance_uid, project_id, project_name, issue_uid, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
SELECT '01M9'||lpad(($1::bigint + x)::text, 22, '0'), $2, $3, $4, $5, 'issue.updated', 'tester', '{}', 1, 0, repeat('b', 64)
FROM generate_series(1, $6::int) AS n(x)`, first, store.InstanceUID(), project.ID, project.Name, issue.UID, n)
		require.NoError(t, err)
		return
	}
	_, err := execer.ExecContext(ctx, `
WITH RECURSIVE seq(x) AS (
	VALUES(1) UNION ALL SELECT x + 1 FROM seq WHERE x < ?
)
INSERT INTO events(uid, origin_instance_uid, project_id, project_name, issue_uid, type, actor, payload, hlc_physical_ms, hlc_counter, content_hash)
SELECT printf('01M9%022d', ? + x), ?, ?, ?, ?, 'issue.updated', 'tester', '{}', 1, 0, ? FROM seq`,
		n, first, store.InstanceUID(), project.ID, project.Name, issue.UID, strings.Repeat("b", 64))
	require.NoError(t, err)
}
