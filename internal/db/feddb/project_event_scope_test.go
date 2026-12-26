package feddb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
)

// A spoke bound to one actor cannot name another author in a pushed whole
// copy's comments, as it cannot in a snapshot.
func TestBoundActorCannotForgeCommentAuthorsInARepeatedImportEvent(t *testing.T) {
	event := db.RemoteEvent{
		EventUID: "00000000000000000000000005",
		Type:     db.RepeatedImportEventType,
		Payload:  []byte(`{"title":"t","status":"open","updated_at":"2026-06-01T09:00:00.000Z","comments":[{"comment_uid":"00000000000000000000000003","author":"mallory","body":"b","created_at":"2026-05-01T10:00:00.000Z"}]}`),
	}
	err := ValidateFederationBoundActorPayload(t.Context(), event, FederationBoundActorCheck{BoundActor: "alice"})
	require.ErrorIs(t, err, db.ErrFederationIngestValidation)
	require.ErrorContains(t, err, "does not match bound actor")

	require.NoError(t, ValidateFederationBoundActorPayload(t.Context(), event, FederationBoundActorCheck{BoundActor: "alice", AllowSnapshotAuthorPreservation: true}))
	require.NoError(t, ValidateFederationBoundActorPayload(t.Context(), event, FederationBoundActorCheck{BoundActor: "mallory"}))
}
