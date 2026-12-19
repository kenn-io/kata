package daemon

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

type legacyProjectionStore interface {
	db.Storage
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Exercise the persisted shape written by the old quarantine skip: it advanced
// the push cursor and stored a skip time in last_sync_at without a sync.
func checkLegacySkipProjection(t *testing.T, store legacyProjectionStore, update string) {
	t.Helper()
	ctx := WithPrincipal(t.Context(), Principal{Kind: PrincipalBootstrap})
	p, err := store.CreateProject(ctx, "legacy-skip")
	require.NoError(t, err)
	binding := pfSpoke(p, nil)
	binding.PushEnabled = true
	_, err = store.UpsertFederationBinding(ctx, binding)
	require.NoError(t, err)
	q, err := store.RecordFederationQuarantine(ctx, db.RecordFederationQuarantineParams{ProjectID: p.ID, Direction: db.FederationQuarantineDirectionPush, FirstEventID: 7, LastEventID: 9, EventUIDs: []string{"fixture-event"}, Error: "rejected", CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	_, err = store.SkipFederationQuarantine(ctx, db.SkipFederationQuarantineParams{ID: q.ID, ProjectID: p.ID, Actor: "operator", Reason: "fixture skip", Now: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)})
	require.NoError(t, err)
	// Recreate the additional timestamp write made by the pre-upgrade code.
	_, err = store.ExecContext(ctx, update, "2026-01-02T00:00:00Z", p.ID)
	require.NoError(t, err)
	cfg := ServerConfig{DB: store, FederationCredentials: newProjectFederationCredentials(t)}
	summaries, err := projectFederationSummaries(ctx, cfg, []db.Project{p})
	require.NoError(t, err)
	require.Nil(t, summaries[p.ID].LastSuccessfulSyncAt)
	require.Equal(t, "unknown", summaries[p.ID].ConnectionState)
	success := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	require.NoError(t, store.RecordFederationSyncPullSuccess(ctx, p.ID, success))
	summaries, err = projectFederationSummaries(ctx, cfg, []db.Project{p})
	require.NoError(t, err)
	require.NotNil(t, summaries[p.ID].LastSuccessfulSyncAt)
	require.True(t, success.Equal(*summaries[p.ID].LastSuccessfulSyncAt))
	require.Equal(t, "connected", summaries[p.ID].ConnectionState)
}

func TestProjectFederationLegacySkipSQLite(t *testing.T) {
	checkLegacySkipProjection(t, openAuthTestDB(t), "UPDATE federation_bindings SET last_sync_at=? WHERE project_id=?")
}
