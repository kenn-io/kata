package sqlitestore

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/db/feddb"
	"go.kenn.io/kata/internal/testenv/sqlcount"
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

// queryRecorder keeps the statements that run through a transaction.
type queryRecorder struct {
	*sql.Tx
	queries []string
	args    [][]any
}

func (r *queryRecorder) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.queries, r.args = append(r.queries, query), append(r.args, args)
	return r.Tx.QueryContext(ctx, query, args...)
}

// Other projects can have long histories. The check must find their moves
// through the index for moves and never read the rest.
func TestFederationAdoptionIdentityCheckUsesMoveIndex(t *testing.T) {
	d, local, groupIDs := seedFederationAdoptionSiblings(t, 2, 2, 2)
	joinedIDs := groupIDs[:2]
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := d.ExecContext(t.Context(), "ANALYZE")
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			tx, err := d.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			recorder := &queryRecorder{Tx: tx}
			err = feddb.CheckFederationProjectIdentityRetirement(t.Context(), recorder, local)
			require.NoError(t, tx.Rollback())
			require.NoError(t, err)

			var checked []int64
			for i, query := range recorder.queries {
				if !strings.Contains(query, "FROM events") {
					continue
				}
				plan := explainQueryPlan(t, d, query, recorder.args[i]...)
				if recorder.args[i][0] == local.ID {
					require.Contains(t, plan, "SEARCH e USING INDEX idx_events_project ", "plan: %s", plan)
					continue
				}
				checked = append(checked, recorder.args[i][0].(int64))
				usesMoveSeek := strings.Contains(plan, "SEARCH e USING INDEX idx_events_project_moves ") ||
					strings.Contains(plan, "SEARCH e USING INDEX idx_events_project_type_id (project_id=? AND type=? AND id>?)")
				require.True(t, usesMoveSeek, "plan: %s", plan)
			}
			require.Subset(t, checked, joinedIDs)
		})
	}
}

func TestFederationGroupFoldProjectionPlan(t *testing.T) {
	d, _, groupIDs := seedFederationAdoptionSiblings(t, 2, 2, 2)
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := d.ExecContext(t.Context(), "ANALYZE")
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			query, args := federationFoldEventsForProjectsQuery(groupIDs, nil, true)
			plan := explainQueryPlan(t, d, query, args...)
			t.Logf("plan:\n%s", plan)
			require.NotContains(t, plan, "SEARCH reset USING INDEX idx_events_issue_uid", "group fold must not scan all issue events for resets")
			require.Contains(t, plan, "SEARCH m USING INDEX idx_events_project_moves ", "group fold must find moves without reading each project's history")
			for line := range strings.SplitSeq(plan, "\n") {
				// A scan through an index still reads every event.
				require.NotRegexp(t, `^SCAN (e|h|m)( |$)`, line, "group fold must not full-scan events")
				if strings.HasPrefix(line, "SCAN reset") {
					require.Contains(t, line, "idx_events_reset_from", "group fold must use the reset partial index")
				}
			}
		})
	}
}

// A larger group must not take more statements.
func TestFederationGroupFoldProjectionReadsGroupOnce(t *testing.T) {
	// Not parallel: the test swaps a package-wide driver hook.
	t.Cleanup(CountStatementsForTest())
	statements := func(siblings int) int64 {
		d, _, groupIDs := seedFederationAdoptionSiblings(t, siblings, 2, 2)
		tx, err := d.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { require.NoError(t, tx.Rollback()) }()
		var counter sqlcount.Counter
		_, err = federationGroupFoldProjection(counter.Context(t.Context()), tx, groupIDs)
		require.NoError(t, err)
		return counter.Count()
	}
	require.Positive(t, statements(1))
	require.Equal(t, statements(1), statements(3))
}

func TestLinkHistoryPayload(t *testing.T) {
	d, _, _ := seedFederationAdoptionSiblings(t, 0, 0, 0)
	dbtest.CheckLinkHistoryPayload(t, d, func(id int64) (string, []any) {
		return federationFoldEventsForProjectsQuery([]int64{id}, nil, true)
	})
}
