package pgstore

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// BenchmarkDeleteIssuesWithClaimHistory times the two bulk issue deletes. The
// deleted issues have no claims of their own, so claims and requests are the
// unrelated history each delete must avoid reading. Every iteration rolls back.
func BenchmarkDeleteIssuesWithClaimHistory(b *testing.B) {
	if testing.Short() {
		b.Skip("requires PostgreSQL")
	}
	for _, size := range []struct{ issues, claims, requests int }{
		{20, 2000, 500},
		{1000, 50_000, 20_000},
	} {
		b.Run(fmt.Sprintf("issues=%d/claims=%d/requests=%d", size.issues, size.claims, size.requests), func(b *testing.B) {
			store, project, stale := seedClaimHistory(b, size.issues, size.claims, size.requests)
			for _, op := range []struct {
				name string
				run  func(*sql.Tx) error
			}{
				{"prune", func(tx *sql.Tx) error { return pruneFederatedIssues(b.Context(), tx, stale, nil) }},
				{"purge", func(tx *sql.Tx) error { return deleteProjectScopedTx(b.Context(), tx, project) }},
			} {
				b.Run(op.name, func(b *testing.B) {
					for b.Loop() {
						b.StopTimer()
						tx, err := store.BeginTx(b.Context(), nil)
						require.NoError(b, err)
						b.StartTimer()
						err = op.run(tx)
						b.StopTimer()
						require.NoError(b, err)
						var left int
						require.NoError(b, tx.QueryRowContext(b.Context(), `SELECT count(*) FROM issues WHERE project_id = $1`, project.ID).Scan(&left))
						require.Zero(b, left)
						require.NoError(b, tx.Rollback())
						b.StartTimer()
					}
				})
			}
		})
	}
}

// seedClaimHistory returns a project of unreferenced issues, and the prune
// input that names them, in a store where another project's issues own all the
// claims and requests.
func seedClaimHistory(b *testing.B, issues, claims, requests int) (*Store, db.Project, *federatedMaterialization) {
	b.Helper()
	ctx := b.Context()
	dsn, cleanup := defaultSchemaTemplate.NewDatabase(b, ctx)
	b.Cleanup(cleanup)
	store, err := Open(ctx, dsn)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, store.Close()) })
	busy, err := store.CreateProject(ctx, "busy-project")
	require.NoError(b, err)
	stale, err := store.CreateProject(ctx, "stale-project")
	require.NoError(b, err)
	exec := func(query string, args ...any) {
		b.Helper()
		_, err := store.ExecContext(ctx, query, args...)
		require.NoError(b, err)
	}
	const claimed = 1000
	for i, project := range []struct {
		id    int64
		count int
	}{{busy.ID, claimed}, {stale.ID, issues}} {
		exec(`INSERT INTO issues(uid,short_id,project_id,title,author)
SELECT $2::int::text||lpad(x::text,25,'0'),lpad(x::text,10,'0'),$3,'issue','worker' FROM generate_series(1,$1::int) x`, project.count, i, project.id)
	}
	exec(`INSERT INTO issue_claims(claim_uid,project_id,issue_id,issue_uid,holder,holder_instance_uid,claim_kind,acquired_at,released_at)
SELECT '2'||lpad(x::text,25,'0'),i.project_id,i.id,i.uid,'worker',$2,'hard','2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z'
FROM generate_series(1,$1::int) x JOIN issues i ON i.uid='0'||lpad((1+x%$3::int)::text,25,'0')`, claims, store.InstanceUID(), claimed)
	exec(`INSERT INTO pending_claim_requests(request_uid,project_id,issue_id,issue_uid,holder,claim_kind,requested_at,resolved_at)
SELECT '3'||lpad(x::text,25,'0'),i.project_id,i.id,i.uid,'worker','hard','2026-01-01T00:00:00.000Z','2026-01-02T00:00:00.000Z'
FROM generate_series(1,$1::int) x JOIN issues i ON i.uid='0'||lpad((1+x%$2::int)::text,25,'0')`, requests, claimed)
	exec(`VACUUM ANALYZE`)

	tx, err := store.BeginTx(ctx, nil)
	require.NoError(b, err)
	defer func() { _ = tx.Rollback() }()
	existing, err := federatedIssueRowsByUID(ctx, tx, stale.ID)
	require.NoError(b, err)
	require.Len(b, existing, issues)
	return store, stale, &federatedMaterialization{projectID: stale.ID, existingIssues: existing}
}
