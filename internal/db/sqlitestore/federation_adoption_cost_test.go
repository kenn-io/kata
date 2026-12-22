package sqlitestore

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func seedFederationAdoptionSiblings(t testing.TB, siblingCount, eventsPerSibling int) (*Store, db.Project, []int64) {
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
		1000, d.InstanceUID(), noise.ID, noise.Name, strings.Repeat("b", 64))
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

func TestFederationAdoptionIdentityCheckPageBudget(t *testing.T) {
	d, local, _ := seedFederationAdoptionSiblings(t, 21, 100)
	conn := pageCountingConn(t, d)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := conn.ExecContext(t.Context(), "ANALYZE")
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			tx, err := conn.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			cronPullPageFetches(t, conn, true)
			require.NoError(t, db.CheckFederationProjectIdentityRetirement(t.Context(), tx, local))
			pages := cronPullPageFetches(t, conn, false)
			t.Logf("CheckFederationProjectIdentityRetirement: %d page fetches", pages)
			require.LessOrEqual(t, pages, 150, "identity retirement check must not full-scan events across unrelated projects")
		})
	}
}

func TestFederationGroupFoldProjectionPageBudget(t *testing.T) {
	d, _, groupIDs := seedFederationAdoptionSiblings(t, 21, 100)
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

func TestLinkHistoryBodyPageBudget(t *testing.T) {
	measure := func(size int) int {
		d, p, _ := seedFederationAdoptionSiblings(t, 0, 0)
		ctx := t.Context()
		binding, err := d.EnableProjectFederation(ctx, p.ID, "tester")
		require.NoError(t, err)
		_, err = d.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<2000)
INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
SELECT printf('01S%023d',x),$1,$2,$3,printf('01A%023d',x),'issue.created','tester',
json_object('body',hex(randomblob($4))),x,0,$5 FROM n`, d.InstanceUID(), p.ID, p.Name, size/2, strings.Repeat("a", 64))
		require.NoError(t, err)
		outside, err := d.CreateProject(ctx, "outside")
		require.NoError(t, err)
		_, err = d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
SELECT replace(uid,'01S','01M'),origin_instance_uid,project_id,project_name,issue_uid,'issue.moved',actor,
json_object('issue_uid',issue_uid,'from_project_uid',$1,'to_project_uid',$2,'from_short_id',substr(issue_uid,-4),'to_short_id',substr(issue_uid,-4)),hlc_physical_ms+2000,0,content_hash
FROM events WHERE type='issue.created' AND hlc_physical_ms<=1000`, outside.UID, p.UID)
		require.NoError(t, err)
		_, err = d.ExecContext(ctx, `UPDATE events SET project_id=$1, project_name=$2 WHERE type='issue.created' AND hlc_physical_ms<=1000`, outside.ID, outside.Name)
		require.NoError(t, err)
		conn := pageCountingConn(t, d)
		tx, err := conn.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, tx.Rollback()) }()
		m := federationMaterialization{binding: binding}
		cronPullPageFetches(t, conn, true)
		require.NoError(t, m.foldLinks(ctx, tx, nil, true, nil))
		return int(cronPullPageFetches(t, conn, false))
	}
	short, long := measure(16), measure(8192)
	// Reading either half of the 2,000 bodies costs at least 2,000 extra
	// pages. Allow less than one extra page per issue in either half.
	require.Less(t, long-short, 1000)
}
