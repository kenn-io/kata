package sqlitestore

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
)

func seedFederationAdoptionSiblings(t testing.TB, siblingCount, eventsPerSibling, noiseEvents int) (*Store, db.Project, []int64) {
	t.Helper()
	d, err := Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	ctx := t.Context()

	groupIDs := make([]int64, 0, siblingCount+1)
	for i := range siblingCount {
		p, err := d.CreateProject(ctx, fmt.Sprintf("sibling-%02d", i))
		require.NoError(t, err)
		_, err = d.UpsertFederationBinding(ctx, db.FederationBinding{
			ProjectID:            p.ID,
			Role:                 db.FederationRoleSpoke,
			HubURL:               "http://hub.example:7373",
			HubProjectID:         int64(i + 1),
			HubProjectUID:        p.UID,
			ReplayHorizonEventID: 1,
			Enabled:              true,
		})
		require.NoError(t, err)
		groupIDs = append(groupIDs, p.ID)

		_, err = d.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<10)
INSERT INTO issues(uid,short_id,project_id,title,author)
SELECT printf('01A%02d%021d',$1,x),printf('%08d',x),$2,'sibling issue','tester' FROM n`, i, p.ID)
		require.NoError(t, err)

		_, err = d.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<$1)
INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
SELECT printf('01S%02d%021d',$2,x),$3,$4,$5,printf('01A%02d%021d',$2,1+(x%10)),'issue.updated','tester',
json_object('issue_uid',printf('01A%02d%021d',$2,1+(x%10)),'title','noise'),x+$2*10000,0,$6 FROM n`,
			eventsPerSibling, i, d.InstanceUID(), p.ID, p.Name, strings.Repeat("a", 64))
		require.NoError(t, err)
	}

	// Non-federated noise project alongside the federated siblings.
	noise, err := d.CreateProject(ctx, "noise-local")
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<10)
INSERT INTO issues(uid,short_id,project_id,title,author)
SELECT printf('01J%023d',x),printf('%08d',x),$1,'local noise issue','tester' FROM n`, noise.ID)
	require.NoError(t, err)
	_, err = d.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<$1)
INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
SELECT printf('01N%023d',x),$2,$3,$4,printf('01J%023d',1+(x%10)),'issue.updated','tester',
json_object('issue_uid',printf('01J%023d',1+(x%10)),'title','local noise'),x+900000,0,$5 FROM n`,
		noiseEvents, d.InstanceUID(), noise.ID, noise.Name, strings.Repeat("b", 64))
	require.NoError(t, err)

	local, err := d.CreateProject(ctx, "adopting-project")
	require.NoError(t, err)
	for i := range 12 {
		_, _, err := d.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: local.ID,
			Title:     fmt.Sprintf("local issue %d", i),
			Author:    "tester",
		})
		require.NoError(t, err)
	}
	groupIDs = append(groupIDs, local.ID)
	return d, local, groupIDs
}

// The check reads each project's moves through an index. Events that are not
// moves must not add to its cost.
func TestFederationAdoptionIdentityCheckPageBudget(t *testing.T) {
	pages := func(events int) (unanalyzed, analyzed int) {
		d, local, _ := seedFederationAdoptionSiblings(t, 3, events, events)
		conn := pageCountingConn(t, d)
		check := func() int {
			tx, err := conn.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			cronPullPageFetches(t, conn, true)
			require.NoError(t, db.CheckFederationProjectIdentityRetirement(t.Context(), tx, local))
			return cronPullPageFetches(t, conn, false)
		}
		unanalyzed = check()
		_, err := conn.ExecContext(t.Context(), "ANALYZE")
		require.NoError(t, err)
		return unanalyzed, check()
	}
	smallUnanalyzed, smallAnalyzed := pages(10)
	largeUnanalyzed, largeAnalyzed := pages(100)
	t.Logf("page fetches with 10 and with 100 events in each other project: %d and %d, analyzed %d and %d",
		smallUnanalyzed, largeUnanalyzed, smallAnalyzed, largeAnalyzed)
	const message = "the identity check must not read events that are not moves"
	require.LessOrEqual(t, largeUnanalyzed, smallUnanalyzed+15, message)
	require.LessOrEqual(t, largeAnalyzed, smallAnalyzed+15, message)
}

func TestFederationGroupFoldProjectionPageBudget(t *testing.T) {
	d, _, groupIDs := seedFederationAdoptionSiblings(t, 21, 100, 1000)
	conn := pageCountingConn(t, d)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := conn.ExecContext(t.Context(), "ANALYZE")
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			query, args := federationFoldEventsForProjectsQuery(groupIDs, nil, true)
			planRows, err := conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
			require.NoError(t, err)
			var details []string
			for planRows.Next() {
				var id, parent, notused int
				var detail string
				require.NoError(t, planRows.Scan(&id, &parent, &notused, &detail))
				details = append(details, detail)
			}
			require.NoError(t, planRows.Close())
			plan := strings.Join(details, "\n")
			t.Logf("plan:\n%s", plan)
			require.NotContains(t, plan, "SCAN e\n", "group fold must not full-scan events")
			require.NotContains(t, plan, "SCAN reset\n", "group fold must use the reset partial index")
			require.NotContains(t, plan, "SEARCH reset USING INDEX idx_events_issue_uid", "group fold must not scan all issue events for resets")
			for _, line := range details {
				require.NotEqual(t, "SCAN e", line, "group fold must not full-scan events")
			}

			tx, err := conn.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			cronPullPageFetches(t, conn, true)
			_, err = federationGroupFoldProjection(t.Context(), tx, groupIDs)
			require.NoError(t, err)
			pages := cronPullPageFetches(t, conn, false)
			t.Logf("federationGroupFoldProjection (22 projects, 3100 events): %d page fetches", pages)
			require.LessOrEqual(t, pages, 350, "group link fold must read each group project once without full-scanning events")
		})
	}
}

func TestLinkHistoryPayload(t *testing.T) {
	d, _, _ := seedFederationAdoptionSiblings(t, 0, 0, 0)
	dbtest.CheckLinkHistoryPayload(t, d, func(id int64) (string, []any) {
		return federationFoldEventsForProjectsQuery([]int64{id}, nil, true)
	})
}
