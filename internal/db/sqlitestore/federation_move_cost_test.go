package sqlitestore_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func seedProjectEventsForKeptCheck(t testing.TB, unrelated int) (*sqlitestore.Store, *sql.DB, db.Project) {
	t.Helper()
	d, path := openTestDBWithPath(t)
	ctx := t.Context()
	project := createProject(ctx, t, d, "busy-project")
	issue, _ := createTesterIssue(ctx, t, d, project.ID, "Busy issue")
	_, err := d.ExecContext(ctx, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?)
 INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_id,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 SELECT printf('%026d',x),?,?,'busy-project',?,?,'issue.updated','tester',json_object('title',printf('Update %d',x)),1,0,? FROM n`,
		unrelated, d.InstanceUID(), project.ID, issue.ID, issue.UID, strings.Repeat("a", 64))
	require.NoError(t, err)
	// Seed a non-local acknowledgment marker so meta has keys in the prefix range.
	_, err = d.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES(?,'1')`,
		db.FederationAcknowledgedEventPrefix+project.UID+"."+fmt.Sprintf("%026d", 1))
	require.NoError(t, err)
	raw, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	raw.SetMaxOpenConns(1)
	return &sqlitestore.Store{DB: raw}, raw, project
}

// HasKeptFederationEvents runs during issue moves and must start from the meta
// markers rather than scanning every event of the project.
func TestHasKeptFederationEvents_PageBudget(t *testing.T) {
	store, raw, project := seedProjectEventsForKeptCheck(t, 2_000)
	ctx := t.Context()
	for _, analyzed := range []bool{false, true} {
		if analyzed {
			_, err := raw.ExecContext(ctx, "ANALYZE")
			require.NoError(t, err)
		}
		t.Run(fmt.Sprintf("analyzed=%t", analyzed), func(t *testing.T) {
			conn, err := raw.Conn(ctx)
			require.NoError(t, err)
			sqlitePageFetches(t, conn, true)
			require.NoError(t, conn.Close())

			kept, err := db.HasKeptFederationEvents(ctx, store, project.ID)
			require.NoError(t, err)
			require.False(t, kept)

			conn, err = raw.Conn(ctx)
			require.NoError(t, err)
			pages := sqlitePageFetches(t, conn, false)
			require.NoError(t, conn.Close())
			t.Logf("2k unrelated events: %d page fetches", pages)
			require.LessOrEqual(t, pages, 32, "kept-event check must not scan unrelated project events")
		})
	}
}
