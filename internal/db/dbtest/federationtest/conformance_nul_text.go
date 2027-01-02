package federationtest

import (
	"encoding/json/jsontext"
	"strings"
	"testing"
	"time"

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
	push := func(id int64, body, metadata string) (db.RemoteEvent, error) {
		issueUID, err := uid.New()
		require.NoError(t, err)
		event := dbtest.NewRemoteEvent(t, project, &issueUID, "issue.created", "worker", origin, 500+id, jsontext.Value(
			`{"uid":"`+issueUID+`","short_id":"`+strings.ToLower(issueUID[len(issueUID)-4:])+`","title":"Cut-off log","body":"`+body+
				`","author":"worker","status":"open","metadata":`+metadata+`,"created_at":"2026-05-23T12:00:00.000Z"}`))
		_, err = store.IngestFederationEvents(ctx, db.FederationIngestParams{
			ProjectID: project.ID, SpokeInstanceUID: origin, BoundActor: "worker",
			Events: []db.FederationIngestEvent{{SourceEventID: id, Event: event}},
		})
		return event, err
	}

	event, err := push(1, `cut\u0000off`, `{}`)
	if backend.Name == "postgres" {
		require.ErrorIs(t, err, db.ErrFederationIngestValidation)
		require.ErrorContains(t, err, *event.IssueUID)
		require.ErrorContains(t, err, "NUL character")
	} else {
		require.NoError(t, err)
		stored, err := store.IssueByUID(ctx, *event.IssueUID, db.IncludeDeletedNo)
		require.NoError(t, err)
		require.Equal(t, "cut\x00off", stored.Body)
	}

	// A metadata key is free text. The spoke reads this message to decide how
	// much to hold back, and "adoption baseline" means the whole project.
	_, err = push(2, "", `{"adoption baseline\u0000`+strings.Repeat("x", 5000)+`":"on"}`)
	if backend.Name == "postgres" {
		require.ErrorIs(t, err, db.ErrFederationIngestValidation)
		require.NotContains(t, err.Error(), "adoption baseline")
		require.Less(t, len(err.Error()), 400)
	} else {
		require.NoError(t, err)
	}

	event, err = push(3, `the escape \\u0000 as text`, `{}`)
	require.NoError(t, err)
	stored, err := store.IssueByUID(ctx, *event.IssueUID, db.IncludeDeletedNo)
	require.NoError(t, err)
	require.Equal(t, `the escape \u0000 as text`, stored.Body)
	return nil
}

// checkFederationRepeatedImportNULActor covers a repeated adoption whose copy
// adds a link. The hub stores that link under its own author, not under the
// actor of the pushed event.
func checkFederationRepeatedImportNULActor(t *testing.T, source db.Storage, backend dbtest.Backend) error {
	h := newRepeatedImportHub(t, source, backend)
	origin, enrollment, events := h.repeatedImportCopy(t, h.target, func(issueUID string, payload map[string]any) {
		if issueUID != h.issueUID {
			return
		}
		repeatedImportShiftUpdatedAt(t, payload, time.Second)
		payload["links"] = []any{map[string]any{"type": "blocks", "to_issue_uid": h.otherUID, "author": "old\x00name"}}
	})
	_, err := pushRepeatedImportBaseline(t, h.hub, h.target.ID, enrollment, origin, events)
	if backend.Name != "postgres" {
		require.NoError(t, err)
		return nil
	}
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.ErrorContains(t, err, h.issueUID)
	require.ErrorContains(t, err, "NUL character")
	return nil
}
