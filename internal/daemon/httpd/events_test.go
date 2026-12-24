package httpd

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kata/internal/db"
)

func TestScopedEventPayloadPreservesTypedEmitterFields(t *testing.T) {
	tests := []struct {
		name      string
		eventType string
		payload   string
		want      map[string]any
	}{
		{
			name:      "close preserves transcript and strips subject",
			eventType: "issue.closed",
			payload:   `{"transcript":{"agent":"codex","session_id":"00000000-0000-4000-8000-000000000001"},"idempotency_key":"private-retry-key","actor_subject":"opaque-host-subject"}`,
			want:      map[string]any{"evidence": nil, "transcript": map[string]any{"agent": "codex", "session_id": "00000000-0000-4000-8000-000000000001"}},
		},
		{
			name:      "metadata diff and revision",
			eventType: "issue.metadata_updated",
			payload:   `{"diff":{"work.attention":"ok"},"revision_new":4,"updated_at":"2026-09-15T01:02:03Z"}`,
			want: map[string]any{
				"diff":         map[string]any{"work.attention": "ok"},
				"revision_new": float64(4),
				"updated_at":   "2026-09-15T01:02:03Z",
			},
		},
		{
			name:      "comment edit timestamp",
			eventType: "issue.comment_edited",
			payload:   `{"comment_uid":"comment-1","body":"updated","edited_at":"2026-09-15T01:02:03Z"}`,
			want: map[string]any{
				"comment_uid": "comment-1",
				"body":        "updated",
				"edited_at":   "2026-09-15T01:02:03Z",
			},
		},
		{
			name:      "scheduled date reached",
			eventType: "issue.scheduled_reached",
			payload:   `{"field":"scheduled_on","value":"2026-09-16","timezone":"UTC","instant":"2026-09-16T00:00:00Z"}`,
			want: map[string]any{
				"field":    "scheduled_on",
				"value":    "2026-09-16",
				"timezone": "UTC",
				"instant":  "2026-09-16T00:00:00Z",
			},
		},
		{
			name:      "cleared priority",
			eventType: "issue.priority_cleared",
			payload:   `{"old_priority":2,"updated_at":"2026-09-15T01:02:03Z"}`,
			want: map[string]any{
				"old_priority": float64(2),
				"updated_at":   "2026-09-15T01:02:03Z",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			projected, projectable := scopedEventPayload(db.Event{Type: tt.eventType, Payload: tt.payload})
			require.True(t, projectable, "known event type must project")
			var got map[string]any
			require.NoError(t, json.Unmarshal([]byte(projected), &got))
			require.Equal(t, tt.want, got)
		})
	}
}

func TestProjectIssueScopedEventRequiresRecordedProject(t *testing.T) {
	issueID := int64(7)
	event := db.Event{
		ID:         11,
		ProjectUID: "outside-project-uid",
		IssueID:    &issueID,
		Type:       "issue.updated",
		Payload:    `{"title":"Old project title"}`,
	}

	_, ok := projectIssueScopedEvent(event, map[int64]struct{}{issueID: {}}, "granted-project-uid")

	require.False(t, ok)
}

func TestScopedEventPayloadRejectsUnknownTypeWithEmptyPayload(t *testing.T) {
	_, ok := scopedEventPayload(db.Event{Type: "issue.future_mutation"})
	require.False(t, ok)
}

// TestScopedEventPayloadProjectsLifecycleAndMoveEvents pins the typed
// projection for the ladder verbs and cross-project moves. The emitters
// (sqlitestore queries_delete.go / queries_move.go and their pgstore twins)
// write fixed payload shapes: soft_deleted carries deleted_at; restored
// carries restored_at + updated_at; moved carries the issue, both project
// UIDs, both short ids, and updated_at. The scoped projection keeps the
// timestamps plus the arrival identity inside the client's own project
// and strips the source project's UID and short id — coordinates of a
// project the scope cannot see.
func TestScopedEventPayloadProjectsLifecycleAndMoveEvents(t *testing.T) {
	tests := []struct {
		name      string
		eventType string
		payload   string
		want      string
	}{
		{
			name:      "soft delete timestamp and reason",
			eventType: "issue.soft_deleted",
			payload:   `{"deleted_at":"2026-09-15T01:02:03Z","reason":"duplicate of the import task"}`,
			want:      `{"deleted_at":"2026-09-15T01:02:03Z","reason":"duplicate of the import task"}`,
		},
		{
			name:      "restore timestamps",
			eventType: "issue.restored",
			payload:   `{"restored_at":"2026-09-15T01:02:03Z","updated_at":"2026-09-15T01:02:04Z"}`,
			want:      `{"restored_at":"2026-09-15T01:02:03Z","updated_at":"2026-09-15T01:02:04Z"}`,
		},
		{
			name:      "move keeps arrival identity, strips source project",
			eventType: "issue.moved",
			payload: `{"issue_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAVX","from_project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAVA",` +
				`"from_short_id":"ab12","to_project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAVB","to_short_id":"cd34",` +
				`"updated_at":"2026-09-15T01:02:03Z"}`,
			want: `{"to_project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAVB","to_short_id":"cd34",` +
				`"updated_at":"2026-09-15T01:02:03Z"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			projected, ok := scopedEventPayload(db.Event{Type: tt.eventType, Payload: tt.payload})
			require.True(t, ok, "lifecycle/move event type must project")
			require.JSONEq(t, tt.want, projected)
		})
	}
}

// TestProjectIssueScopedEventAcceptsLifecycleAndMoveEvents covers the
// envelope-level projection: an in-scope lifecycle or move event must be
// delivered (not fail closed into a scoped reset) once its payload type is
// known, and the redaction of ContentHash / OriginInstanceUID still applies.
func TestProjectIssueScopedEventAcceptsLifecycleAndMoveEvents(t *testing.T) {
	issueID := int64(9)
	tests := []struct {
		eventType string
		payload   string
	}{
		{eventType: "issue.soft_deleted", payload: `{"deleted_at":"2026-09-15T01:02:03Z"}`},
		{eventType: "issue.restored", payload: `{"restored_at":"2026-09-15T01:02:03Z","updated_at":"2026-09-15T01:02:03Z"}`},
		{eventType: "issue.moved", payload: `{"from_project_uid":"01ARZ3NDEKTSV4RRFFQ69G5FAVA","to_project_uid":"granted-project-uid","to_short_id":"cd34","updated_at":"2026-09-15T01:02:03Z"}`},
	}
	for _, tt := range tests {
		t.Run(tt.eventType, func(t *testing.T) {
			event := db.Event{
				ID: 21, ProjectUID: "granted-project-uid", IssueID: &issueID,
				Type: tt.eventType, Payload: tt.payload,
				ContentHash: "sha-secret", OriginInstanceUID: "instance-uid",
			}
			projected, ok := projectIssueScopedEvent(event, map[int64]struct{}{issueID: {}}, "granted-project-uid")
			require.True(t, ok, "in-scope lifecycle/move event must stay visible")
			require.Empty(t, projected.ContentHash)
			require.Empty(t, projected.OriginInstanceUID)
			require.NotContains(t, projected.Payload, "from_project_uid")
		})
	}
}

func TestScopedLinksChangedReportPayloadRequiresPairedAuthorizedUIDs(t *testing.T) {
	payload := `{"related_added":["hidden-short-id"],"related_added_uids":[]}`
	projected := scopedLinksChangedReportPayload(payload, map[string]struct{}{"allowed-uid": {}})
	require.Empty(t, projected)
	require.NotContains(t, projected, "hidden-short-id")
}
