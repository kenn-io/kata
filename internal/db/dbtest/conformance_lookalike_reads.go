package dbtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func checkLiveClaimsByIssues(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	other, err := store.CreateProject(ctx, "live-claims-other-project")
	require.NoError(t, err)
	held := createCursorIssue(ctx, t, store, project.ID, "held work")
	released := createCursorIssue(ctx, t, store, project.ID, "released work")
	unclaimed := createCursorIssue(ctx, t, store, project.ID, "unclaimed work")
	elsewhere := createCursorIssue(ctx, t, store, other.ID, "work in another project")
	principal := db.ClaimPrincipal{HolderInstanceUID: mustUID(t), Holder: "alice", ClientKind: "agent"}
	now := time.Date(2026, 7, 15, 20, 0, 0, 0, time.UTC)
	for _, target := range []db.Issue{held, released, elsewhere} {
		_, err := store.AcquireClaim(ctx, db.AcquireClaimParams{
			ProjectID: target.ProjectID, IssueRef: target.UID, Principal: principal, ClaimKind: "hard", Now: now,
		})
		require.NoError(t, err)
	}
	_, err = store.ReleaseClaim(ctx, db.ReleaseClaimParams{
		ProjectID: project.ID, IssueRef: released.UID, Principal: principal, Reason: "done", Now: now.Add(time.Second),
	})
	require.NoError(t, err)

	claims, err := store.LiveClaimsByIssues(ctx, project.ID,
		[]int64{held.ID, released.ID, unclaimed.ID, elsewhere.ID, held.ID + 1_000_000})
	require.NoError(t, err)
	require.Len(t, claims, 1)
	assert.Equal(t, "alice", claims[held.ID].Holder)
	assert.Equal(t, held.UID, claims[held.ID].IssueUID)
	assert.Equal(t, "hard", claims[held.ID].ClaimKind)
	empty, err := store.LiveClaimsByIssues(ctx, project.ID, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
	return nil
}

func checkEffectiveCloseMessages(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	project := createCursorProject(ctx, t, store)
	other, err := store.CreateProject(ctx, "close-messages-other-project")
	require.NoError(t, err)
	closed := createCursorIssue(ctx, t, store, project.ID, "closed once")
	reclosed := createCursorIssue(ctx, t, store, project.ID, "closed twice")
	reopened := createCursorIssue(ctx, t, store, project.ID, "closed then reopened")
	open := createCursorIssue(ctx, t, store, project.ID, "never closed")
	synced := createCursorIssue(ctx, t, store, project.ID, "closed, then reopened and closed by sync")
	restated := createCursorIssue(ctx, t, store, project.ID, "closed, then reopened and closed by restatements")
	elsewhere := createCursorIssue(ctx, t, store, other.ID, "closed in another project")
	moved := createCursorIssue(ctx, t, store, other.ID, "closed, then moved in")
	closeIssue := func(issue db.Issue, message string) {
		t.Helper()
		_, _, _, err := store.CloseIssue(ctx, issue.ID, "done", "worker", message, nil)
		require.NoError(t, err)
	}
	reopen := func(issue db.Issue) {
		t.Helper()
		_, _, _, err := store.ReopenIssue(ctx, issue.ID, "worker")
		require.NoError(t, err)
	}
	closeIssue(closed, "shipped the callback fix")
	closeIssue(reclosed, "first attempt")
	reopen(reclosed)
	closeIssue(reclosed, "second attempt held")
	closeIssue(reopened, "closed too early")
	reopen(reopened)
	closeIssue(synced, "closed here before the sync")
	closeIssue(restated, "closed here before the restatements")
	closeIssue(elsewhere, "closed elsewhere")
	closeIssue(moved, "closed before the move")

	// A provider sync changes status with issue.updated events, which carry no
	// close message and replace the close above.
	binding, err := store.UpsertIssueSyncBinding(ctx, db.UpsertIssueSyncBindingParams{ProjectID: project.ID, Provider: "github", SourceKey: "github:example-repository", RemoteID: "example-repository", DisplayName: "example-owner/example-repo", Config: []byte(`{}`), IntervalSeconds: 60})
	require.NoError(t, err)
	mapping, err := store.UpsertImportMapping(ctx, db.ImportMappingParams{ProjectID: project.ID, Source: binding.SourceKey, ObjectType: "issue", ExternalID: "issue-id:123", IssueID: &synced.ID})
	require.NoError(t, err)
	startedAt := synced.CreatedAt.Add(time.Hour)
	_, claimed, err := store.ClaimIssueSyncBinding(ctx, binding.ID, binding.Provider, startedAt, startedAt.Add(-time.Hour))
	require.NoError(t, err)
	require.True(t, claimed)
	for i, status := range []string{"open", "closed"} {
		changed, _, err := store.(db.IssueStatusWriter).ObserveIssueStatus(ctx, db.IssueStatusObservationParams{
			Guard:     db.IssueSyncImportGuard{BindingID: binding.ID, Provider: binding.Provider, StartedAt: startedAt},
			MappingID: mapping.ID, ExternalID: mapping.ExternalID, IssueUID: synced.UID, Status: status,
			Observation: db.IssueStatusObservation{Raw: &status, Version: startedAt.Add(time.Duration(i) * time.Minute)},
		})
		require.NoError(t, err)
		require.True(t, changed)
	}
	// So does a restatement of the issue that a hub accepted from a repeated import.
	origin := mustUID(t)
	for i, status := range []string{"open", "closed"} {
		event := newRemoteEvent(t, project, &restated.UID, db.RepeatedImportEventType, "hub-actor", origin,
			time.Now().Add(time.Duration(i+1)*time.Hour).UnixMilli(),
			IssueDocument(t, restated.UID, jsontext.Value(`{"title":"`+restated.Title+`","status":"`+status+`"}`)))
		inserted, err := store.InsertRemoteEvent(ctx, project.ID, event)
		require.NoError(t, err)
		require.True(t, inserted)
	}
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: moved.ID, FromProjectID: other.ID, ToProjectID: project.ID, IfMatchRev: moved.Revision + 1, Actor: "worker"})
	require.NoError(t, err)

	messages, err := store.EffectiveCloseMessages(ctx, project.ID,
		[]string{closed.UID, reclosed.UID, reopened.UID, open.UID, synced.UID, restated.UID, elsewhere.UID, moved.UID})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		closed.UID:   "shipped the callback fix",
		reclosed.UID: "second attempt held",
		moved.UID:    "closed before the move",
	}, messages)
	empty, err := store.EffectiveCloseMessages(ctx, project.ID, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)
	return nil
}
