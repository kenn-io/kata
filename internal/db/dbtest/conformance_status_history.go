package dbtest

import (
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// A status history read returns every event that can change an issue's status
// or the close it rests on, in every project the issue has been in, and none of
// its other edits.
func checkIssueStatusHistory(t *testing.T, store db.Storage) error {
	t.Helper()
	ctx := t.Context()
	source := createCursorProject(ctx, t, store)
	target, err := store.CreateProject(ctx, "status-history-target")
	require.NoError(t, err)
	issue := createCursorIssue(ctx, t, store, source.ID, "closed, edited, and moved")
	other := createCursorIssue(ctx, t, store, source.ID, "another issue")
	_, _, _, err = store.CloseIssue(ctx, other.ID, "done", "worker", "closed the other issue", nil)
	require.NoError(t, err)

	_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "worker", "closed the first time", nil)
	require.NoError(t, err)
	_, err = store.PatchIssueMetadata(ctx, db.PatchIssueMetadataIn{IssueID: issue.ID, Actor: "worker",
		Patch: map[string]jsontext.Value{"table.status": jsontext.Value(`"status"`)}})
	require.NoError(t, err)
	body := `Quotes "status" and "closed_at".`
	_, _, _, err = store.EditIssue(ctx, db.EditIssueParams{IssueID: issue.ID, Body: &body, Actor: "worker"})
	require.NoError(t, err)
	_, _, _, err = store.ReopenIssue(ctx, issue.ID, "worker")
	require.NoError(t, err)

	origin := MustUID(t)
	clock := time.Now().Add(time.Hour).UnixMilli()
	for i, remote := range []struct {
		eventType string
		payload   jsontext.Value
	}{
		{"issue.updated", jsontext.Value(`{"title":"Renamed"}`)},
		{"issue.updated", jsontext.Value(`{"status":"closed"}`)},
		{"issue.updated", jsontext.Value(`{"closed_at":null}`)},
		{db.RepeatedImportEventType, IssueDocument(t, issue.UID, jsontext.Value(`{"title":"Restated","status":"open"}`))},
		{"issue.snapshot", IssueDocument(t, issue.UID, jsontext.Value(`{"title":"Snapshot","status":"open"}`))},
	} {
		inserted, err := store.InsertRemoteEvent(ctx, source.ID, NewRemoteEvent(t, source, &issue.UID,
			remote.eventType, "hub-actor", origin, clock+int64(i), remote.payload))
		require.NoError(t, err)
		require.True(t, inserted)
	}
	current, err := store.IssueByID(ctx, issue.ID)
	require.NoError(t, err)
	_, err = store.MoveIssueProject(ctx, db.MoveIssueProjectIn{IssueID: issue.ID, FromProjectID: source.ID,
		ToProjectID: target.ID, IfMatchRev: current.Revision, Actor: "worker"})
	require.NoError(t, err)
	_, _, _, err = store.CloseIssue(ctx, issue.ID, "done", "worker", "closed after the move", nil)
	require.NoError(t, err)

	want := []string{
		"issue.created", "issue.closed", "issue.reopened",
		`issue.updated {"status":"closed"}`, `issue.updated {"closed_at":null}`,
		db.RepeatedImportEventType, "issue.snapshot", "issue.moved", "issue.closed",
	}
	var got []string
	for afterID := int64(0); ; {
		page, err := store.EventsAfter(ctx, db.EventsAfterParams{AfterID: afterID, IssueUID: issue.UID, StatusHistory: true, Limit: 2})
		require.NoError(t, err)
		for _, event := range page {
			name := event.Type
			if name == "issue.updated" {
				name += " " + event.Payload
			}
			got = append(got, name)
			afterID = event.ID
		}
		if len(page) < 2 {
			break
		}
	}
	assert.Equal(t, want, got)
	return nil
}
