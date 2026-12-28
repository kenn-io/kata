package crondb

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// A workflow list returns retained history only for workflows whose row is
// older than an event or absent, so superseded revisions and the live row's
// own event are skipped.
func TestRestoredHeldWorkflowsSkipsSupersededHistory(t *testing.T) {
	const (
		project  = "01M40000000000000000000005"
		origin   = "01M40000000000000000000006"
		workflow = "01M40000000000000000000007"
	)
	eventPayload := func(definition string) string {
		return fmt.Sprintf(`{"project_uid":%q,"uid":%q,"name":"Inspect","author":"worker","created_at":"2026-11-04T00:00:00Z","updated_at":"2026-11-04T00:00:00Z","definition":%s}`, project, workflow, definition)
	}
	rows := map[int]int{}
	for _, history := range []int{0, 16} {
		w := &referenceWork{}
		pool := sql.OpenDB(referenceConnector{w})
		pool.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = pool.Close() })
		for _, q := range []string{
			`CREATE TABLE cron_workflows(project_id INTEGER,uid TEXT PRIMARY KEY,definition_event_uid TEXT,definition_hlc_json TEXT)`,
			`CREATE TABLE events(project_id INTEGER,uid TEXT PRIMARY KEY,type TEXT,origin_instance_uid TEXT,hlc_physical_ms INTEGER,hlc_counter INTEGER,payload TEXT)`,
		} {
			_, err := pool.ExecContext(t.Context(), q)
			require.NoError(t, err)
		}
		current := "01M40000000000000000000100"
		_, err := pool.ExecContext(t.Context(), `INSERT INTO cron_workflows VALUES(1,$1,$2,$3)`, workflow, current, fmt.Sprintf(`{"version":1,"physical_ms":2000,"counter":0,"origin_instance_uid":%q}`, origin))
		require.NoError(t, err)
		for i := range history {
			_, err = pool.ExecContext(t.Context(), `INSERT INTO events VALUES(1,$1,'cron.workflow.updated',$2,$3,0,$4)`, fmt.Sprintf("01M4%022d", i+200), origin, 1000+i, eventPayload(`null`))
			require.NoError(t, err)
		}
		_, err = pool.ExecContext(t.Context(), `INSERT INTO events VALUES(1,$1,'cron.workflow.updated',$2,2000,0,$3)`, current, origin, eventPayload(`{"version":1,"steps":[{"key":"inspect","kind":"command","command":"true"}]}`))
		require.NoError(t, err)
		*w = referenceWork{}
		held, err := CronSQL{Query: pool}.restoredHeldWorkflows(t.Context(), db.CronList{ProjectID: 1})
		require.NoError(t, err)
		require.Empty(t, held)
		rows[history] = w.rows
		if history == 16 {
			// A newer unsupported event still surfaces as held using the joined row state.
			_, err = pool.ExecContext(t.Context(), `INSERT INTO events VALUES(1,$1,'cron.workflow.updated',$2,3000,0,$3)`, "01M40000000000000000000999", origin, eventPayload(`null`))
			require.NoError(t, err)
			held, err = CronSQL{Query: pool}.restoredHeldWorkflows(t.Context(), db.CronList{ProjectID: 1})
			require.NoError(t, err)
			require.Equal(t, []string{workflow}, held)
		}
	}
	require.Zero(t, rows[0], "live workflow's own event is not returned")
	require.Equal(t, rows[0], rows[16], "superseded revisions are not returned")
}
