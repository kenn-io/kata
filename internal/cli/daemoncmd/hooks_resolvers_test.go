package daemoncmd

import (
	"encoding/json/jsontext"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/testfix"
	"go.kenn.io/kata/internal/uid"
)

// Events synced from another computer carry the issue UID but no local issue ID.
func TestIssueResolverFindsIssueOfSyncedEvent(t *testing.T) {
	ctx := t.Context()
	store, err := testfix.OpenSQLite(ctx, filepath.Join(t.TempDir(), "kata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	other, err := store.CreateProject(ctx, "other-project")
	require.NoError(t, err)
	origin, err := uid.New()
	require.NoError(t, err)
	synced := func(title string) (db.Issue, db.Event) {
		t.Helper()
		owner := "bob"
		issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: title, Author: "alice", Owner: &owner, Labels: []string{"urgent"}})
		require.NoError(t, err)
		remote := dbtest.NewRemoteEvent(t, project, &issue.UID, "issue.closed", "worker", origin, created.HLCPhysicalMS+1, jsontext.Value(`{"reason":"done"}`))
		_, err = store.InsertRemoteEvent(ctx, project.ID, remote)
		require.NoError(t, err)
		events, err := store.EventsByUIDs(ctx, project.ID, []string{remote.EventUID})
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.Nil(t, events[0].IssueID)
		return issue, events[0]
	}
	resolve := makeIssueResolver(store)

	issue, event := synced("Synced task")
	got, err := resolve(ctx, event)
	require.NoError(t, err)
	require.Equal(t, issue.UID, got.UID)
	require.Equal(t, "Synced task", got.Title)
	require.Equal(t, "bob", got.Owner)
	require.Equal(t, []string{"urgent"}, got.Labels)

	moved, event := synced("Moved task")
	moved, err = store.IssueByID(ctx, moved.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: moved.ID, FromProjectID: project.ID, ToProjectID: other.ID, IfMatchRev: moved.Revision, Actor: "alice"})
	require.NoError(t, err)
	_, err = resolve(ctx, event)
	require.ErrorContains(t, err, "no longer in project")
}
