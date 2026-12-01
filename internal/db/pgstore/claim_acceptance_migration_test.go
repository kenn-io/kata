package pgstore_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
)

func TestClaimAcceptanceMigration(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "claim_acceptance_upgrade"
	config := pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap}
	store, err := pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "claim-upgrade")
	require.NoError(t, err)
	issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "claim", Author: "tester"})
	require.NoError(t, err)
	pending, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{ProjectID: project.ID, IssueRef: issue.UID, Principal: db.ClaimPrincipal{Holder: "tester", HolderInstanceUID: store.InstanceUID(), ClientKind: "cli"}, ClaimKind: "hard"})
	require.NoError(t, err)
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.ExecContext(ctx, `ALTER TABLE claim_acceptance_upgrade.pending_claim_requests DROP COLUMN accepted_upstream`)
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, `ALTER TABLE claim_acceptance_upgrade.pending_claim_requests DROP COLUMN retry_delay_ms`)
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, `UPDATE claim_acceptance_upgrade.meta SET value='58' WHERE key='schema_version'`)
	require.NoError(t, err)
	store, err = pgstore.OpenWithConfig(ctx, dsn, config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.MarkPendingClaimAccepted(ctx, pending.RequestUID, "pending upstream", time.Now()))
	require.NoError(t, store.MarkPendingClaimAttempt(ctx, pending.RequestUID, "status refresh failed", time.Now()))
	requests, err := store.ListPendingClaimRequests(ctx, project.ID, 0)
	require.NoError(t, err)
	require.Len(t, requests, 1)
	require.True(t, requests[0].AcceptedUpstream)
}
