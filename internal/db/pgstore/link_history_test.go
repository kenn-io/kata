package pgstore

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestLinkHistoryBodyBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	ParallelTestSlot(t)
	ctx := t.Context()
	measure := func(size int) int {
		t.Helper()
		dsn, cleanup := defaultSchemaTemplate.NewDatabase(t, ctx)
		t.Cleanup(cleanup)
		d, err := Open(ctx, dsn)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, d.Close()) })
		p, err := d.CreateProject(ctx, "hub-project")
		require.NoError(t, err)
		_, err = d.EnableProjectFederation(ctx, p.ID, "tester")
		require.NoError(t, err)
		issue := func(title string) db.Issue {
			i, _, err := d.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: title, Author: "tester"})
			require.NoError(t, err)
			return i
		}
		a, b := issue("first"), issue("second")
		const linked = `{"links":[{"type":"related","to_issue_uid":"01HZNQ7VFPK1XGD8R5MABCD4EZ"}]}`
		// Use independent chunks so TOAST cannot compress the long bodies away.
		_, err = d.ExecContext(ctx, `INSERT INTO events(uid,origin_instance_uid,project_id,project_name,issue_uid,type,actor,payload,hlc_physical_ms,hlc_counter,content_hash)
 SELECT '01S'||lpad(x::text,23,'0'),$1,$2,$3,'01A'||lpad(x::text,23,'0'),'issue.created','tester',
 CASE WHEN x > 2000 THEN $5::text
 ELSE json_build_object('body',(SELECT string_agg(md5(random()::text||x::text||y::text),'') FROM generate_series(1,$4::int) g(y)))::text END,x,0,repeat('a',64)
 FROM generate_series(1,6000) n(x)`, d.InstanceUID(), p.ID, p.Name, size/32, linked)
		require.NoError(t, err)
		_, err = d.ExecContext(ctx, "ANALYZE events")
		require.NoError(t, err)
		recorder := AttachQueryRecorderForTest(t, d, dsn, Config{Schema: "kata"})
		ev := pgRemoteEvent(t, p, "01HZNQ7VFPK1XGD8R5MABCD4EZ", a.UID, "issue.linked", "tester", fmt.Sprintf(`{"issue_uid":%q,"from_uid":%q,"to_uid":%q,"type":"related"}`, a.UID, a.UID, b.UID), 9000000000000)
		result, err := d.IngestFederationEvents(recorder.Context(ctx), db.FederationIngestParams{ProjectID: p.ID, SpokeInstanceUID: ev.OriginInstanceUID, Events: []db.FederationIngestEvent{{SourceEventID: 1, Event: ev}}})
		require.NoError(t, err)
		require.EqualValues(t, 1, result.Accepted)
		for _, q := range recorder.Queries() {
			if !strings.Contains(q.SQL, "WITH target_projects AS MATERIALIZED") {
				continue
			}
			var bytes int
			require.NoError(t, d.QueryRowContext(ctx, "SELECT sum(octet_length(payload)) FROM ("+q.SQL+") history", q.Args...).Scan(&bytes))
			require.Less(t, bytes, 4000*len(linked)+20000)
			// With little work memory a global list of linked documents
			// spills and gets scanned once per link-free creation.
			tx, err := d.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, tx.Rollback()) }()
			_, err = tx.ExecContext(ctx, "SET LOCAL work_mem = '64kB'")
			require.NoError(t, err)
			var raw []byte
			require.NoError(t, tx.QueryRowContext(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+q.SQL, q.Args...).Scan(&raw))
			var plans []struct {
				Plan struct {
					TempReads int `json:"Temp Read Blocks"`
					Hits      int `json:"Shared Hit Blocks"`
					Reads     int `json:"Shared Read Blocks"`
				}
			}
			require.NoError(t, json.Unmarshal(raw, &plans))
			require.Len(t, plans, 1)
			require.Less(t, plans[0].Plan.TempReads, 2000)
			blocks := plans[0].Plan.Hits + plans[0].Plan.Reads
			require.Positive(t, blocks)
			return blocks
		}
		t.Fatal("missing group read")
		return 0
	}
	short, long := measure(32), measure(8192)
	require.InDelta(t, short, long, 500)
}
