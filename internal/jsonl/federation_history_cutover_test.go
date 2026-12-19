package jsonl

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/sqlitestore"
)

func TestCutoverPreservesPrivateFederationHistory(t *testing.T) {
	t.Setenv("KATA_HOME", t.TempDir())
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "source.db")
	source, err := sqlitestore.Open(ctx, path)
	require.NoError(t, err)
	project, err := source.CreateProject(ctx, "history-spoke")
	require.NoError(t, err)
	issue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Current", Author: "tester"})
	require.NoError(t, err)
	completedIssue, _, err := source.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Completed", Author: "tester"})
	require.NoError(t, err)
	_, err = source.UpsertFederationBinding(ctx, db.FederationBinding{ProjectID: project.ID, Role: db.FederationRoleSpoke, HubURL: "http://127.0.0.1:7373", HubProjectID: 42, HubProjectUID: project.UID, ReplayHorizonEventID: 20, PullCursorEventID: 23, Actor: "tester", Enabled: true})
	require.NoError(t, err)
	require.NoError(t, source.PutFederationHistoryPage(ctx, db.FederationHistoryPage{Transfer: db.FederationHistoryTransfer{ProjectID: project.ID, IssueUID: issue.UID, HorizonEventID: 20}}))
	page, err := source.FederationHistory(ctx, project.ID, issue.UID, 0, 100)
	require.NoError(t, err)
	page.Events = []db.FederationHistoryEvent{{EventUID: "01HZNQ7VFPK1XGD8R5MABCD4H1", HubEventID: 3, ContentHash: "private-hash", Envelope: []byte(`{ "private_marker": "raw audit page" }`)}}
	require.NoError(t, source.PutFederationHistoryPage(ctx, page))
	want, err := source.FederationHistory(ctx, project.ID, issue.UID, 0, 100)
	require.NoError(t, err)
	require.Equal(t, int64(3), want.Transfer.AcknowledgedThroughEventID)
	require.False(t, want.Transfer.Complete)
	require.NoError(t, source.PutFederationHistoryPage(ctx, db.FederationHistoryPage{Transfer: db.FederationHistoryTransfer{ProjectID: project.ID, IssueUID: completedIssue.UID, HorizonEventID: 20}}))
	completed, err := source.FederationHistory(ctx, project.ID, completedIssue.UID, 0, 100)
	require.NoError(t, err)
	completed.Transfer.Complete = true
	require.NoError(t, source.PutFederationHistoryPage(ctx, completed))
	completed, err = source.FederationHistory(ctx, project.ID, completedIssue.UID, 0, 100)
	require.NoError(t, err)
	require.True(t, completed.Transfer.Complete)
	var portable bytes.Buffer
	require.NoError(t, Export(ctx, source, &portable, ExportOptions{IncludeDeleted: true}))
	require.NotContains(t, portable.String(), "private_marker")
	require.NotContains(t, portable.String(), "private-hash")
	require.NoError(t, source.Close())

	// Schema 65 is current: exercise the actual version-aware cutover export and
	// import pipeline directly, without inventing a future schema or downgrading it.
	exportPath, targetPath := path+".jsonl", path+".target"
	count, err := exportCutoverSource(ctx, path, exportPath)
	require.NoError(t, err)
	require.NoError(t, importCutoverTarget(ctx, exportPath, targetPath, count))
	target, err := sqlitestore.Open(ctx, targetPath)
	require.NoError(t, err)
	_, err = target.FederationHistory(ctx, project.ID, issue.UID, 0, 100)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = target.ExecContext(ctx, `CREATE TRIGGER reject_history BEFORE INSERT ON federation_history_events BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	require.NoError(t, err)
	require.NoError(t, target.Close())
	require.ErrorContains(t, copyCutoverFederationHistory(ctx, path, targetPath, 65), "injected failure")
	target, err = sqlitestore.Open(ctx, targetPath)
	require.NoError(t, err)
	_, err = target.FederationHistory(ctx, project.ID, issue.UID, 0, 100)
	require.ErrorIs(t, err, db.ErrNotFound)
	_, err = target.ExecContext(ctx, `DROP TRIGGER reject_history`)
	require.NoError(t, err)
	require.NoError(t, target.Close())
	require.NoError(t, copyCutoverFederationHistory(ctx, path, targetPath, 65))
	target, err = sqlitestore.Open(ctx, targetPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = target.Close() })
	got, err := target.FederationHistory(ctx, project.ID, issue.UID, 0, 100)
	require.NoError(t, err)
	require.Equal(t, want, got)
	gotCompleted, err := target.FederationHistory(ctx, project.ID, completedIssue.UID, 0, 100)
	require.NoError(t, err)
	require.Equal(t, completed, gotCompleted)
	got.Events = []db.FederationHistoryEvent{{EventUID: "01HZNQ7VFPK1XGD8R5MABCD4H2", HubEventID: 7, ContentHash: "next-hash", Envelope: []byte(`{"next":true}`)}}
	require.NoError(t, target.PutFederationHistoryPage(ctx, got))
	resumed, err := target.FederationHistory(ctx, project.ID, issue.UID, 0, 100)
	require.NoError(t, err)
	require.Equal(t, int64(7), resumed.Transfer.AcknowledgedThroughEventID)
	require.Len(t, resumed.Events, 2)
}

func TestCutoverSkipsPrivateHistoryForOldSchema(t *testing.T) {
	// Older schemas have no history tables and must not open either path.
	require.NoError(t, copyCutoverFederationHistory(t.Context(), filepath.Join(t.TempDir(), "missing-source"), filepath.Join(t.TempDir(), "missing-target"), 64))
}
