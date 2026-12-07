package db

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// A workflow list reads retained history only for workflows whose row is
// older than an event, so superseded revisions cost nothing per list.
func TestRestoredHeldWorkflowsSkipsSupersededHistory(t *testing.T) {
	const workflow = "01M40000000000000000000007"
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
		_, err := pool.ExecContext(t.Context(), `INSERT INTO cron_workflows VALUES(1,$1,$2,'{"version":1,"physical_ms":2000,"counter":0,"origin_instance_uid":"01M40000000000000000000006"}')`, workflow, current)
		require.NoError(t, err)
		for i := range history {
			_, err = pool.ExecContext(t.Context(), `INSERT INTO events VALUES(1,$1,'cron.workflow.updated','01M40000000000000000000006',$2,0,$3)`, fmt.Sprintf("01M4%022d", i+200), 1000+i, fmt.Sprintf(`{"uid":%q,"definition":null}`, workflow))
			require.NoError(t, err)
		}
		_, err = pool.ExecContext(t.Context(), `INSERT INTO events VALUES(1,$1,'cron.workflow.updated','01M40000000000000000000006',2000,0,$2)`, current, fmt.Sprintf(`{"uid":%q}`, workflow))
		require.NoError(t, err)
		*w = referenceWork{}
		held, err := CronSQL{Query: pool}.restoredHeldWorkflows(t.Context(), CronList{ProjectID: 1})
		require.NoError(t, err)
		require.Empty(t, held)
		rows[history] = w.rows
	}
	require.Equal(t, rows[0], rows[16], "superseded revisions are not read")
}
