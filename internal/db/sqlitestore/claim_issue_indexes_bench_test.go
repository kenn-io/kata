package sqlitestore

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// BenchmarkDeleteIssuesWithClaimHistory times the two bulk issue deletes. The
// deleted issues have no claims of their own, so claims and requests are the
// unrelated history each delete must avoid reading. Every iteration rolls back.
func BenchmarkDeleteIssuesWithClaimHistory(b *testing.B) {
	for _, size := range []struct{ issues, claims, requests int }{
		{20, 2000, 500},
		{1000, 50_000, 20_000},
	} {
		b.Run(fmt.Sprintf("issues=%d/claims=%d/requests=%d", size.issues, size.claims, size.requests), func(b *testing.B) {
			d, project, stale := seedClaimHistory(b, size.issues, size.claims, size.requests)
			for _, op := range []struct {
				name string
				run  func(*sql.Tx) error
			}{
				{"prune", func(tx *sql.Tx) error { return deleteUnreferencedFederatedIssues(b.Context(), tx, stale) }},
				{"purge", func(tx *sql.Tx) error { return deleteProjectScoped(b.Context(), tx, project.ID) }},
			} {
				b.Run(op.name, func(b *testing.B) {
					for b.Loop() {
						b.StopTimer()
						tx, err := d.BeginTx(b.Context(), nil)
						require.NoError(b, err)
						b.StartTimer()
						err = op.run(tx)
						b.StopTimer()
						require.NoError(b, err)
						var left int
						require.NoError(b, tx.QueryRowContext(b.Context(), `SELECT count(*) FROM issues WHERE project_id = ?`, project.ID).Scan(&left))
						require.Zero(b, left)
						require.NoError(b, tx.Rollback())
						b.StartTimer()
					}
				})
			}
		})
	}
}

// seedClaimHistory returns a project of unreferenced issues, keyed by UID, in a
// store where another project's issues own all the claims and requests.
func seedClaimHistory(b *testing.B, issues, claims, requests int) (*Store, db.Project, map[string]int64) {
	b.Helper()
	ctx := b.Context()
	d, err := Open(ctx, filepath.Join(b.TempDir(), "kata.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, d.Close()) })
	busy, err := d.CreateProject(ctx, "busy-project")
	require.NoError(b, err)
	stale, err := d.CreateProject(ctx, "stale-project")
	require.NoError(b, err)
	exec := func(query string, args ...any) {
		b.Helper()
		_, err := d.ExecContext(ctx, query, args...)
		require.NoError(b, err)
	}
	const claimed = 1000
	for i, project := range []struct {
		id    int64
		count int
	}{{busy.ID, claimed}, {stale.ID, issues}} {
		exec(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?1)
INSERT INTO issues(uid,short_id,project_id,title,author)
SELECT printf('%d%025d',?2,x),printf('%010d',x),?3,'issue','worker' FROM n`, project.count, i, project.id)
	}
	exec(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?1)
INSERT INTO issue_claims(claim_uid,project_id,issue_id,issue_uid,holder,holder_instance_uid,claim_kind,acquired_at,released_at)
SELECT printf('2%025d',x),i.project_id,i.id,i.uid,'worker',?2,'hard','2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z'
FROM n JOIN issues i ON i.uid=printf('0%025d',1+x%?3)`, claims, d.InstanceUID(), claimed)
	exec(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?1)
INSERT INTO pending_claim_requests(request_uid,project_id,issue_id,issue_uid,holder,claim_kind,requested_at,resolved_at)
SELECT printf('3%025d',x),i.project_id,i.id,i.uid,'worker','hard','2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z'
FROM n JOIN issues i ON i.uid=printf('0%025d',1+x%?2)`, requests, claimed)

	rows, err := d.QueryContext(ctx, `SELECT uid, id FROM issues WHERE project_id = ?`, stale.ID)
	require.NoError(b, err)
	defer func() { _ = rows.Close() }()
	ids := make(map[string]int64, issues)
	for rows.Next() {
		var uid string
		var id int64
		require.NoError(b, rows.Scan(&uid, &id))
		ids[uid] = id
	}
	require.NoError(b, rows.Err())
	return d, stale, ids
}
