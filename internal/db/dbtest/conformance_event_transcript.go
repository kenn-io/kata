package dbtest

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/transcript"
)

// CheckEventTranscript exercises session stamps across storage operations.
func CheckEventTranscript(t *testing.T, store db.Storage, backend Backend) error {
	project, err := store.CreateProject(t.Context(), "transcript-project")
	require.NoError(t, err)
	ctx := db.WithEventTranscript(t.Context(), transcript.Stamp{Transcript: transcript.Transcript{Agent: "worker", SessionID: "one"}, Project: project.Name})
	issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Example", Author: "worker"})
	require.NoError(t, err)
	require.NotContains(t, created.Payload, `"transcript"`)
	peer, _, err := store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: project.ID, Title: "Peer", Author: "worker"})
	require.NoError(t, err)
	check := func(event db.Event) {
		t.Helper()
		require.Contains(t, event.Payload, `"session_id":"one"`, event.Type)
		hash, e := db.EventContentHash(db.EventHashInput{UID: event.UID, OriginInstanceUID: event.OriginInstanceUID, ProjectUID: event.ProjectUID, ProjectName: event.ProjectName, IssueUID: event.IssueUID, RelatedIssueUID: event.RelatedIssueUID, Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS, HLCCounter: event.HLCCounter, CreatedAt: event.CreatedAt.UTC().Format(db.EventTimestampFormat), Payload: []byte(event.Payload)})
		require.NoError(t, e)
		require.Equal(t, event.ContentHash, hash)
	}
	edit, err := store.EditIssueAtomic(ctx, db.EditIssueAtomicParams{IssueID: issue.ID, Actor: "worker", Title: new("Updated"), AddRelated: []int64{peer.ID}})
	require.NoError(t, err)
	require.Len(t, edit.Events, 2)
	for _, event := range edit.Events {
		check(event)
	}
	_, event, err := store.AddLabelAndEvent(ctx, issue.ID, db.LabelEventParams{EventType: "issue.labeled", Label: "example", Actor: "worker"})
	require.NoError(t, err)
	check(event)
	removed, err := store.RemoveLabelAndEvent(ctx, issue.ID, db.LabelEventParams{EventType: "issue.unlabeled", Label: "example", Actor: "worker"})
	require.NoError(t, err)
	check(removed)
	patch, err := store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "worker", Patch: map[string]jsontext.Value{"example": []byte(`"value"`)}})
	require.NoError(t, err)
	check(patch.Event)
	_, owner, _, err := store.UpdateOwner(ctx, issue.ID, new("worker"), "worker")
	require.NoError(t, err)
	require.NotContains(t, owner.Payload, `"transcript"`)

	_, priority, _, err := store.UpdatePriority(ctx, issue.ID, new(int64(2)), "worker")
	require.NoError(t, err)
	check(*priority)
	_, cleared, _, err := store.UpdatePriority(ctx, issue.ID, nil, "worker")
	require.NoError(t, err)
	check(*cleared)
	params := db.LinkEventParams{EventType: "issue.linked", EventIssueID: issue.ID, FromShortID: issue.ShortID, FromUID: issue.UID, ToShortID: peer.ShortID, ToUID: peer.UID, Actor: "worker"}
	link, linked, err := store.CreateLinkAndEvent(ctx, db.CreateLinkParams{FromIssueID: issue.ID, ToIssueID: peer.ID, Type: "blocks", Author: "worker"}, params)
	require.NoError(t, err)
	check(linked)
	params.EventType = "issue.unlinked"
	unlinked, err := store.DeleteLinkAndEvent(ctx, link, params)
	require.NoError(t, err)
	check(unlinked)
	_, closed, _, err := store.CloseIssue(ctx, issue.ID, "done", "worker", "Verified the example work.", []db.Evidence{{Type: "test", Command: "go test ./internal/example"}})
	require.NoError(t, err)
	require.NotContains(t, closed.Payload, `"transcript"`)
	_, reopened, _, err := store.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)
	check(*reopened)
	_, deleted, _, err := store.SoftDeleteIssue(ctx, issue.ID, "worker", "example")
	require.NoError(t, err)
	check(*deleted)
	_, restored, _, err := store.RestoreIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)
	check(*restored)
	destination, err := store.CreateProject(t.Context(), "destination-project")
	require.NoError(t, err)
	latest, err := store.IssueByID(ctx, peer.ID)
	require.NoError(t, err)
	moveCtx := db.WithEventTranscript(ctx, transcript.Stamp{Transcript: transcript.Transcript{Agent: "worker", SessionID: "one"}, Project: destination.Name})
	moved, err := store.MoveIssueProject(moveCtx, db.MoveIssueProjectIn{IssueID: peer.ID, FromProjectID: project.ID, ToProjectID: destination.ID, IfMatchRev: latest.Revision, Actor: "worker"})
	require.NoError(t, err)
	check(*moved.Event)
	records, err := CollectImportRecords(t.Context(), store, db.ExportFilter{})
	require.NoError(t, err)
	target := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, target.Close()) })
	require.NoError(t, target.ImportReplay(db.WithEventTranscript(t.Context(), transcript.Stamp{Transcript: transcript.Transcript{Agent: "other", SessionID: "two"}}), records, db.ImportOptions{}))
	copiedProject, err := target.ProjectByUID(t.Context(), project.UID)
	require.NoError(t, err)
	retained, err := target.EventsByUIDs(t.Context(), copiedProject.ID, []string{event.UID, patch.Event.UID})
	require.NoError(t, err)
	require.Len(t, retained, 2)
	originals := map[string]db.Event{event.UID: event, patch.Event.UID: patch.Event}
	for _, got := range retained {
		require.Equal(t, originals[got.UID].Payload, got.Payload)
		require.Equal(t, originals[got.UID].ContentHash, got.ContentHash)
	}
	copied, err := target.IssueByUID(t.Context(), issue.UID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, "Updated", copied.Title)

	return nil
}
