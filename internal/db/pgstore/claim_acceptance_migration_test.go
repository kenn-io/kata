package pgstore_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
	"go.kenn.io/kata/internal/uid"
)

func TestClaimAcceptanceMigrationUpgradesVersion56(t *testing.T) {
	ctx := t.Context()
	dsn, cleanup := testenv.NewPostgresContainer(t, ctx)
	t.Cleanup(cleanup)
	const schema = "claim_acceptance_upgrade"
	store, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	project, err := store.CreateProject(ctx, "claim-upgrade")
	require.NoError(t, err)
	instance, err := uid.New()
	require.NoError(t, err)
	var requests []db.PendingClaimRequest
	for _, title := range []string{"accepted", "accepted retry", "waiting", "new"} {
		issue, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "worker"})
		require.NoError(t, err)
		claim, err := store.EnqueuePendingClaim(ctx, db.PendingClaimParams{ProjectID: project.ID, IssueRef: issue.ShortID, Principal: db.ClaimPrincipal{HolderInstanceUID: instance, Holder: "worker", ClientKind: "agent"}, ClaimKind: "hard"})
		require.NoError(t, err)
		requests = append(requests, claim)
	}
	now := time.Now().UTC()
	for i, message := range []string{db.PendingClaimAcceptedPrefix, db.PendingClaimAcceptedPrefix + ": hub unavailable", "waiting for hub: unavailable"} {
		require.NoError(t, store.MarkPendingClaimAttempt(ctx, requests[i].RequestUID, message, now))
	}
	require.NoError(t, store.Close())
	admin, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	_, err = admin.ExecContext(ctx, `ALTER TABLE claim_acceptance_upgrade.pending_claim_requests DROP COLUMN accepted_upstream;
UPDATE claim_acceptance_upgrade.meta SET value='56' WHERE key='schema_version'`)
	require.NoError(t, err)
	upgraded, err := pgstore.OpenWithConfig(ctx, dsn, pgstore.Config{Schema: schema, SchemaMode: pgstore.SchemaModeBootstrap})
	require.NoError(t, err)
	t.Cleanup(func() { _ = upgraded.Close() })
	version, err := upgraded.SchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, db.CurrentSchemaVersion(), version)
	pending, err := upgraded.ListPendingClaimRequests(ctx, project.ID, 10)
	require.NoError(t, err)
	require.Len(t, pending, len(requests))
	byUID := make(map[string]db.PendingClaimRequest, len(pending))
	for _, claim := range pending {
		byUID[claim.RequestUID] = claim
	}
	for i, claim := range requests {
		got, ok := byUID[claim.RequestUID]
		require.True(t, ok)
		require.Equal(t, i < 2, got.AcceptedUpstream)
		if i < 3 {
			require.NotNil(t, got.LastError)
		} else {
			require.Nil(t, got.LastError)
		}
	}
}
