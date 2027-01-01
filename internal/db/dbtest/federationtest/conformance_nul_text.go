package federationtest

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/dbtest"
	"go.kenn.io/kata/internal/uid"
)

// checkFederationIngestNULText covers text with a NUL character that a spoke
// saved before Kata refused it. SQLite hubs already exchange such history, so
// they keep accepting it. PostgreSQL can't store it, and must refuse the event
// as invalid so the spoke holds back that task alone.
func checkFederationIngestNULText(t *testing.T, store db.Storage, backend dbtest.Backend) error {
	ctx := t.Context()
	project, err := store.CreateProject(ctx, "hub-project")
	require.NoError(t, err)
	_, err = store.EnableProjectFederation(ctx, project.ID, "worker")
	require.NoError(t, err)
	origin, err := uid.New()
	require.NoError(t, err)
	push := func(id int64, body string) (db.RemoteEvent, error) {
		issueUID, err := uid.New()
		require.NoError(t, err)
		event := dbtest.NewRemoteEvent(t, project, &issueUID, "issue.created", "worker", origin, 500+id, jsontext.Value(
			`{"uid":"`+issueUID+`","short_id":"`+strings.ToLower(issueUID[len(issueUID)-4:])+`","title":"Cut-off log","body":"`+body+
				`","author":"worker","status":"open","metadata":{},"created_at":"2026-05-23T12:00:00.000Z"}`))
		_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: project.ID, SpokeInstanceUID: origin, BoundActor: "worker",
			Events: []db.FederationIngestEvent{{SourceEventID: id, Event: event}},
		})
		return event, err
	}

	event, err := push(1, `cut\u0000off`)
	if backend.Name == "postgres" {
		require.ErrorIs(t, err, db.ErrFederationIngestValidation)
		require.ErrorContains(t, err, *event.IssueUID)
		require.ErrorContains(t, err, "/body")
	} else {
		require.NoError(t, err)
		stored, err := store.IssueByUID(ctx, *event.IssueUID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "cut\x00off", stored.Body)
	}

	event, err = push(2, `the escape \\u0000 as text`)
	require.NoError(t, err)
	stored, err := store.IssueByUID(ctx, *event.IssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, `the escape \u0000 as text`, stored.Body)
	return nil
}
