package dbtest

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/transcript"
)

func checkEventTranscript(t *testing.T, store db.Storage, backend Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "example-project")
	require.NoError(t, err)
	var batch []db.FederationIngestEvent
	var ids []string
	for _, session := range []*transcript.Transcript{nil, {Agent: "example", SessionID: "one", URL: "https://viewer.example/sessions/example/one"}} {
		since := time.Now().Add(-time.Minute)
		key := "sessionless"
		if session != nil {
			key = session.SessionID
		}
		issue, created, err := store.CreateIssue(ctx, db.CreateIssueParams{
			ProjectID: project.ID, Title: "Example", Author: "writer", Transcript: session,
			IdempotencyKey: key, IdempotencyFingerprint: "create-fingerprint",
		})
		require.NoError(t, err)
		params := db.CreateCommentParams{
			IssueID: issue.ID, Author: "writer", Body: "Finding", Transcript: session, ExpectedProjectID: project.ID + 1,
			IdempotencyKey: "comment", IdempotencyFingerprint: "comment-fingerprint",
		}
		var related *string
		if session == nil {
			target, err := createFixtureIssue(ctx, store, project.ID, "Target", "finder", nil)
			require.NoError(t, err)
			finding, _, err := store.CreateComment(ctx, db.CreateCommentParams{IssueID: target.ID, Author: "finder", Body: "Question"})
			require.NoError(t, err)
			params.ReplyToUID, params.ReplyKind = finding.UID, "reply"
			related = &target.ShortID
		}
		_, _, err = store.CreateComment(ctx, params)
		require.ErrorIs(t, err, db.ErrIssueProjectChanged)
		params.ExpectedProjectID = project.ID
		_, commented, err := store.CreateComment(ctx, params)
		require.NoError(t, err)
		creation, err := store.LookupIdempotency(ctx, project.ID, key, since)
		require.NoError(t, err)
		require.NotNil(t, creation)
		require.Equal(t, created.Payload, creation.Event.Payload)
		require.Equal(t, &issue.ShortID, creation.Event.IssueShortID)
		reply, err := store.LookupCommentIdempotency(ctx, issue.UID, params.IdempotencyKey, since)
		require.NoError(t, err)
		require.NotNil(t, reply)
		require.Equal(t, commented.Payload, reply.Event.Payload)
		require.Equal(t, &issue.ShortID, reply.Event.IssueShortID)
		require.Equal(t, related, reply.Event.RelatedIssueShortID)
		for _, event := range []db.Event{created, commented} {
			if session == nil {
				require.NotContains(t, event.Payload, `"transcript"`)
				continue
			}
			var payload struct {
				Transcript *transcript.Transcript `json:"transcript"`
			}
			require.NoError(t, json.Unmarshal([]byte(event.Payload), &payload))
			require.Equal(t, session, payload.Transcript)
			ids = append(ids, event.UID)
			batch = append(batch, db.FederationIngestEvent{SourceEventID: event.ID, Event: remoteEventFromStored(event)})
		}
	}

	// A same-version hub retains the complete payload for the next hop.
	// The separately provisioned old-executable test covers version skew.
	hub := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, hub.Close()) })
	hp, err := hub.CreateProjectWithUID(ctx, project.Name, project.UID)
	require.NoError(t, err)
	_, err = hub.EnableProjectFederation(ctx, hp.ID, "operator")
	require.NoError(t, err)
	result, err := hub.IngestFederationEvents(ctx, db.FederationIngestParams{
		ProjectID: hp.ID, SpokeInstanceUID: store.InstanceUID(), BoundActor: "writer", Events: batch,
	})
	require.NoError(t, err)
	require.Equal(t, 2, result.Accepted)
	verify := func(peer db.Storage, pid int64) []db.RemoteEvent {
		t.Helper()
		events, err := peer.EventsByUIDs(ctx, pid, ids)
		require.NoError(t, err)
		require.Len(t, events, 2)
		var remote []db.RemoteEvent
		for i, event := range events {
			got := remoteEventFromStored(event)
			require.Equal(t, batch[i].Event.Payload, got.Payload)
			require.Equal(t, batch[i].Event.ContentHash, got.ContentHash)
			require.Equal(t, got.ContentHash, remoteEventHash(t, got))
			remote = append(remote, got)
		}
		return remote
	}
	pulled := verify(hub, hp.ID)
	spoke := backend.Open(t)
	t.Cleanup(func() { require.NoError(t, spoke.Close()) })
	sp, err := spoke.CreateProjectWithUID(ctx, project.Name, project.UID)
	require.NoError(t, err)
	_, err = spoke.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID: sp.ID, Role: db.FederationRoleSpoke, HubURL: "https://hub.example", HubProjectID: hp.ID,
		HubProjectUID: hp.UID, Enabled: true, Actor: "writer",
	})
	require.NoError(t, err)
	_, err = spoke.InsertRemoteEvents(ctx, sp.ID, pulled)
	require.NoError(t, err)
	verify(spoke, sp.ID)
	return nil
}
