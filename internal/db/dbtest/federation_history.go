package dbtest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// RunFederationHistory checks the same page, rollback and clear semantics on
// both backends, including a reply that races a clear.
func RunFederationHistory(t *testing.T, store db.Storage) {
	ctx := t.Context()
	p, err := store.CreateProject(ctx, "history-spoke")
	require.NoError(t, err)
	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: p.ID, Title: "Current", Author: "tester"})
	require.NoError(t, err)
	_, err = store.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: p.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373", HubProjectID: 42, HubProjectUID: p.UID, ReplayHorizonEventID: 20, PullCursorEventID: 23, Actor: "tester", Enabled: true})
	require.NoError(t, err)
	start := db.FederationHistoryPage{Transfer: db.FederationHistoryTransfer{ProjectID: p.ID, IssueUID: issue.UID, HorizonEventID: 20}}
	require.NoError(t, store.PutFederationHistoryPage(ctx, start))
	read := func() db.FederationHistoryPage {
		t.Helper()
		page, err := store.FederationHistory(ctx, p.ID, issue.UID, 0, 100)
		require.NoError(t, err)
		return page
	}
	page := read()
	event := db.FederationHistoryEvent{EventUID: created.UID, HubEventID: 3, ContentHash: "conflict", Envelope: []byte(`{"type":"issue.created"}`)}
	page.Events = []db.FederationHistoryEvent{event}
	require.ErrorIs(t, store.PutFederationHistoryPage(ctx, page), db.ErrFederationHistoryHashConflict)
	require.Zero(t, read().Transfer.AcknowledgedThroughEventID)
	page.Events[0].ContentHash = created.ContentHash
	require.NoError(t, store.PutFederationHistoryPage(ctx, page))
	_, err = store.(interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}).ExecContext(ctx, `UPDATE issues SET deleted_at=$1 WHERE uid=$2`, "2026-01-01T00:00:00Z", issue.UID)
	require.NoError(t, err)
	got := read()
	require.Equal(t, int64(3), got.Transfer.AcknowledgedThroughEventID)
	require.Equal(t, page.Events, got.Events)
	n, err := store.ClearFederationHistory(ctx, p.ID, issue.UID)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.ErrorIs(t, store.PutFederationHistoryPage(ctx, page), db.ErrRemoteEventConflict)
	_, err = store.FederationHistory(ctx, p.ID, issue.UID, 0, 100)
	require.ErrorIs(t, err, db.ErrNotFound)
	require.NoError(t, store.PutFederationHistoryPage(ctx, start))
	replacement := read()
	require.NotEqual(t, page.Transfer.StartedAt, replacement.Transfer.StartedAt)
	require.ErrorIs(t, store.PutFederationHistoryPage(ctx, page), db.ErrRemoteEventConflict)
	require.Equal(t, replacement, read())
	require.NoError(t, store.ResetFederatedProject(ctx, p.ID, 30, 29))
	_, err = store.FederationHistory(ctx, p.ID, issue.UID, 0, 100)
	require.ErrorIs(t, err, db.ErrNotFound)
}
