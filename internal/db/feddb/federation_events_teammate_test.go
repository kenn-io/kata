package feddb

import (
	"encoding/json"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

func TestCanonicalizeFederationSnapshotAuthors(t *testing.T) {
	issueUID := "01HZZZZZZZZZZZZZZZZZZZZZ01"
	event := db.RemoteEvent{
		EventUID:          "01HZZZZZZZZZZZZZZZZZZZZZ02",
		OriginInstanceUID: "01HZZZZZZZZZZZZZZZZZZZZZ03",
		ProjectUID:        "01HZZZZZZZZZZZZZZZZZZZZZ04",
		ProjectName:       "example-project",
		IssueUID:          &issueUID,
		Type:              "issue.snapshot",
		Actor:             "original-author",
		HLCPhysicalMS:     1,
		CreatedAt:         time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC),
		Payload:           jsontext.Value(`{"author":"original-author","comments":[{"comment_uid":"comment-1","author":"original-author","teammate":"reviewer-7","body":"review","created_at":"2026-09-13T12:00:00Z"}]}`),
	}
	var err error
	event.ContentHash, err = db.EventContentHash(db.EventHashInput{
		UID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID,
		ProjectUID: event.ProjectUID, ProjectName: event.ProjectName, IssueUID: event.IssueUID,
		Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS,
		CreatedAt: event.CreatedAt.Format(db.EventTimestampFormat), Payload: event.Payload,
	})
	require.NoError(t, err)

	got, err := CanonicalizeFederationSnapshotAuthors(event, "adoption-agent")
	require.NoError(t, err)
	var payload struct {
		Comments []struct {
			Author   string `json:"author"`
			Teammate string `json:"teammate"`
		} `json:"comments"`
	}
	require.NoError(t, json.Unmarshal(got.Payload, &payload))
	require.Len(t, payload.Comments, 1)
	assert.Equal(t, "adoption-agent", payload.Comments[0].Author)
	assert.Equal(t, "reviewer-7", payload.Comments[0].Teammate)
	wantHash, err := db.EventContentHash(db.EventHashInput{
		UID: got.EventUID, OriginInstanceUID: got.OriginInstanceUID,
		ProjectUID: got.ProjectUID, ProjectName: got.ProjectName, IssueUID: got.IssueUID,
		Type: got.Type, Actor: got.Actor, HLCPhysicalMS: got.HLCPhysicalMS,
		CreatedAt: got.CreatedAt.Format(db.EventTimestampFormat), Payload: got.Payload,
	})
	require.NoError(t, err)
	assert.Equal(t, wantHash, got.ContentHash)
	assert.NotEqual(t, event.ContentHash, got.ContentHash)

	event.Type = "issue.close_history"
	event.Payload = jsontext.Value(`{"close_uid":"01HZZZZZZZZZZZZZZZZZZZZZ05","author":"original-author","created_at":"2026-09-13T12:00:00Z","hlc_physical_ms":1789300800000,"hlc_counter":0,"reason":"done"}`)
	event.ContentHash, err = db.RemoteEventContentHash(event)
	require.NoError(t, err)
	canonical, err := CanonicalizeFederationSnapshotAuthors(event, "adoption-agent")
	require.NoError(t, err)
	closeEvent, err := db.AdoptionCloseEvent(canonical)
	require.NoError(t, err)
	require.Equal(t, "adoption-agent", closeEvent.Actor)
}
