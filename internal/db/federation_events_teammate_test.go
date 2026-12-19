package db

import (
	"encoding/json"
	"encoding/json/jsontext"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalizeFederationSnapshotAuthorsPreservesCommentTeammate(t *testing.T) {
	issueUID := "01HZZZZZZZZZZZZZZZZZZZZZ01"
	event := RemoteEvent{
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
	event.ContentHash, err = EventContentHash(EventHashInput{
		UID: event.EventUID, OriginInstanceUID: event.OriginInstanceUID,
		ProjectUID: event.ProjectUID, ProjectName: event.ProjectName, IssueUID: event.IssueUID,
		Type: event.Type, Actor: event.Actor, HLCPhysicalMS: event.HLCPhysicalMS,
		CreatedAt: event.CreatedAt.Format(EventTimestampFormat), Payload: event.Payload,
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
	wantHash, err := EventContentHash(EventHashInput{
		UID: got.EventUID, OriginInstanceUID: got.OriginInstanceUID,
		ProjectUID: got.ProjectUID, ProjectName: got.ProjectName, IssueUID: got.IssueUID,
		Type: got.Type, Actor: got.Actor, HLCPhysicalMS: got.HLCPhysicalMS,
		CreatedAt: got.CreatedAt.Format(EventTimestampFormat), Payload: got.Payload,
	})
	require.NoError(t, err)
	assert.Equal(t, wantHash, got.ContentHash)
	assert.NotEqual(t, event.ContentHash, got.ContentHash)
}

func TestValidateFederationEntries(t *testing.T) {
	for _, test := range []struct {
		name      string
		eventType string
		payload   string
		wantError bool
	}{
		{name: "comment absent", eventType: "issue.commented", payload: `{}`},
		{name: "comment null", eventType: "issue.commented", payload: `{"teammate":null}`},
		{name: "comment empty", eventType: "issue.commented", payload: `{"teammate":""}`},
		{name: "snapshot absent", eventType: "issue.snapshot", payload: `{"comments":[{}]}`},
		{name: "snapshot null", eventType: "issue.snapshot", payload: `{"comments":[{"teammate":null}]}`},
		{name: "snapshot empty", eventType: "issue.snapshot", payload: `{"comments":[{"teammate":""}]}`},
		{name: "created valid", eventType: "issue.created", payload: `{"comments":[{"teammate":"reviewer-7"}]}`},
		{name: "created absent", eventType: "issue.created", payload: `{"comments":[{}]}`},
		{name: "created null", eventType: "issue.created", payload: `{"comments":[{"teammate":null}]}`},
		{name: "created empty", eventType: "issue.created", payload: `{"comments":[{"teammate":""}]}`},
		{name: "metadata remains generic", eventType: "issue.snapshot", payload: `{"metadata":{"teammate":"@opaque"}}`},
		{name: "comment invalid handle", eventType: "issue.commented", payload: `{"teammate":"@invalid"}`, wantError: true},
		{name: "comment non-string", eventType: "issue.commented", payload: `{"teammate":42}`, wantError: true},
		{name: "snapshot invalid handle", eventType: "issue.snapshot", payload: `{"comments":[{"teammate":"@invalid"}]}`, wantError: true},
		{name: "snapshot non-string", eventType: "issue.snapshot", payload: `{"comments":[{"teammate":42}]}`, wantError: true},
		{name: "created invalid handle", eventType: "issue.created", payload: `{"comments":[{"teammate":"@invalid"}]}`, wantError: true},
		{name: "created non-string", eventType: "issue.created", payload: `{"comments":[{"teammate":42}]}`, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateFederationEntries(test.eventType, "event-1", jsontext.Value(test.payload))
			if test.wantError {
				assert.ErrorIs(t, err, ErrFederationIngestValidation)
				assert.ErrorContains(t, err, "teammate")
				assert.ErrorContains(t, err, test.eventType)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestEventTranscriptValidation(t *testing.T) {
	for _, kind := range []string{"issue.created", "issue.commented"} {
		for _, tc := range []struct {
			name, payload string
			invalid       bool
		}{
			{"absent", `{}`, false},
			{"null", `{"transcript":null}`, false},
			{"valid", `{"transcript":{"agent":"example","session_id":"one","url":"https://viewer.example/one"}}`, false},
			{"session", `{"transcript":{"agent":"codex","session_id":"invalid"}}`, true},
			{"string", `{"transcript":"invalid"}`, true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				err := ValidateFederationEntries(kind, "event-1", jsontext.Value(tc.payload))
				if tc.invalid {
					assert.ErrorIs(t, err, ErrFederationIngestValidation)
					assert.ErrorContains(t, err, "transcript")
				} else {
					require.NoError(t, err)
				}
			})
		}
		t.Run(kind+"/credentials", func(t *testing.T) {
			// Import must validate the stored locator even when the session ID is valid.
			event := &EventExport{Type: kind, UID: "event-1", Payload: jsontext.Value(`{"transcript":{"agent":"example","session_id":"one","url":"https://user:secret@viewer.example/one"}}`)}
			err := ValidateImportReplay([]ImportRecord{event}, ImportOptions{})
			require.ErrorIs(t, err, ErrFederationIngestValidation)
			require.ErrorContains(t, err, "transcript URL")
		})
	}
}

func TestValidateFederationPlanningZones(t *testing.T) {
	for _, test := range []struct {
		kind, payload string
		invalid       bool
	}{
		{"issue.created", `{"metadata":{"scheduled_on":"2026-01-15T09:00[Europe/Paris]"}}`, false},
		{"issue.created", `{"metadata":{"scheduled_on":"2026-01-15T09:00[Example/SenderOnly]"}}`, true},
		{"issue.metadata_updated", `{"diff":{"deadline_on":{"to":"2026-01-15[Example/SenderOnly]"}}}`, true},
		{"issue.moved", `{"snapshot":{"metadata":{"scheduled_on":"2026-01-15[Example/SenderOnly]"}}}`, true},
		{"issue.snapshot", `{"metadata":{"scheduled_on":"2026-01-15T09:00"}}`, false},
	} {
		err := ValidateFederationEntries(test.kind, "event-1", jsontext.Value(test.payload))
		if test.invalid {
			require.ErrorIs(t, err, ErrFederationIngestValidation, test.kind)
		} else {
			require.NoError(t, err, test.kind)
		}
	}
}
